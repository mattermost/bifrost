// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package server

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/mattermost/mattermost-server/v5/mlog"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Version information, assigned by ldflags
var (
	CommitHash string
	BuildDate  string
)

// Server contains all the necessary information to run Bifrost
type Server struct {
	cfg          Config
	srv          *http.Server
	serviceSrv   *http.Server
	logger       *mlog.Logger
	client       *http.Client
	getHostFn    func(bucket, endPoint string) string
	lookupAddrFn func(addr string) (names []string, err error)
	// creds is the single source of signing credentials. It is chosen once in
	// New and never replaced; callers must sign with the values it returns.
	creds   *credentials.Credentials
	metrics *metrics
}

// New creates a new Bifrost server
func New(cfg Config) *Server {
	// All settings are same as DefaultTransport,
	// with MaxConnsPerHost and ResponseHeaderTimeout added.
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
				DualStack: true,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxConnsPerHost:       cfg.ServiceSettings.MaxConnsPerHost,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: time.Duration(cfg.ServiceSettings.ResponseHeaderTimeoutSecs) * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
	}

	server := &http.Server{
		Addr:         cfg.ServiceSettings.Host,
		ReadTimeout:  time.Duration(cfg.ServiceSettings.ReadTimeoutSecs) * time.Second,
		WriteTimeout: time.Duration(cfg.ServiceSettings.WriteTimeoutSecs) * time.Second,
		IdleTimeout:  time.Duration(cfg.ServiceSettings.IdleTimeoutSecs) * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:               tls.VersionTLS12,
			PreferServerCipherSuites: true,
			CurvePreferences: []tls.CurveID{
				tls.CurveP256,
			},
		},
	}

	s := &Server{
		srv:    server,
		client: client,
		logger: mlog.NewLogger(&mlog.LoggerConfiguration{
			ConsoleJson:   cfg.LogSettings.ConsoleJSON,
			ConsoleLevel:  strings.ToLower(cfg.LogSettings.ConsoleLevel),
			EnableConsole: cfg.LogSettings.EnableConsole,
			EnableFile:    cfg.LogSettings.EnableFile,
			FileJson:      cfg.LogSettings.FileJSON,
			FileLevel:     strings.ToLower(cfg.LogSettings.FileLevel),
			FileLocation:  cfg.LogSettings.FileLocation,
		}),
		cfg:     cfg,
		creds:   newCredentials(cfg.S3Settings),
		metrics: newMetrics(),
	}

	if cfg.ServiceSettings.ServiceHost != "" {
		serviceMux := mux.NewRouter()
		s.serviceSrv = &http.Server{
			Addr:         cfg.ServiceSettings.ServiceHost,
			Handler:      serviceMux,
			ReadTimeout:  60 * time.Second,
			WriteTimeout: 60 * time.Second,
			IdleTimeout:  30 * time.Second,
		}
		serviceMux.HandleFunc("/health", s.healthHandler).Methods("GET")
		serviceMux.Handle("/metrics", s.metrics.metricsHandler())
	}

	if usesIAMRoleCredentials(cfg.S3Settings) {
		s.logger.Info("no static S3 credentials configured, using IAM role credentials")
	} else {
		s.logger.Info("using static S3 credentials")
	}

	s.getHostFn = s.getHost
	s.lookupAddrFn = net.LookupAddr
	s.srv.Handler = s.withRecovery(s.handler())

	return s
}

// usesIAMRoleCredentials reports whether no static key pair is configured, in
// which case credentials are obtained from the environment (IRSA web identity,
// EKS Pod Identity, ECS task role or EC2 instance metadata).
func usesIAMRoleCredentials(settings AmazonS3Settings) bool {
	return settings.AccessKeyID == "" && settings.SecretAccessKey == ""
}

// newCredentials returns the credentials provider for the given settings.
// The decision is made once at startup from the configuration.
func newCredentials(settings AmazonS3Settings) *credentials.Credentials {
	if usesIAMRoleCredentials(settings) {
		// credentials.IAM handles, in order: AWS_WEB_IDENTITY_TOKEN_FILE +
		// AWS_ROLE_ARN (IRSA), ECS container credentials, EKS Pod Identity,
		// and finally the EC2 instance metadata service. Credentials are
		// cached and refreshed before they expire.
		return credentials.NewIAM("")
	}
	return credentials.NewStatic(settings.AccessKeyID, settings.SecretAccessKey, "", credentials.SignatureV4)
}

// Start starts the server
func (s *Server) Start() error {
	var wg sync.WaitGroup

	errChan := make(chan error, 2)
	wg.Add(1)
	go func() {
		s.logger.Info("server started", mlog.String("host", s.cfg.ServiceSettings.Host))
		var err error
		if s.cfg.ServiceSettings.TLSCertFile != "" && s.cfg.ServiceSettings.TLSKeyFile != "" {
			err = s.srv.ListenAndServeTLS(s.cfg.ServiceSettings.TLSCertFile, s.cfg.ServiceSettings.TLSKeyFile)
		} else {
			err = s.srv.ListenAndServe()
		}
		errChan <- err
		wg.Done()
	}()

	wg.Add(1)
	go func() {
		if s.serviceSrv != nil {
			errChan <- s.serviceSrv.ListenAndServe()
		}
		wg.Done()
	}()

	wg.Wait()
	close(errChan)
	for err := range errChan {
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	return nil
}

// Stop stops the server
func (s *Server) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := s.srv.Shutdown(ctx); err != nil {
		return err
	}

	if s.serviceSrv != nil {
		if err := s.serviceSrv.Shutdown(ctx); err != nil {
			return err
		}
	}

	return nil
}

func (s *Server) withRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if x := recover(); x != nil {
				s.logger.Error("recovered from a panic",
					mlog.String("url", r.URL.String()),
					mlog.Any("error", x),
					mlog.String("stack", string(debug.Stack())))
			}
		}()
		next.ServeHTTP(w, r)
	})
}
