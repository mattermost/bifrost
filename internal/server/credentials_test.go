// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mattermost/mattermost-server/v5/mlog"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rotatingProvider hands out a new credential set on every Retrieve call,
// simulating temporary role credentials that are refreshed over time.
type rotatingProvider struct {
	mu sync.Mutex
	n  int
}

func (p *rotatingProvider) Retrieve() (credentials.Value, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n++
	return credentials.Value{
		AccessKeyID:     fmt.Sprintf("ASIAROTATED%d", p.n),
		SecretAccessKey: fmt.Sprintf("secret-%d", p.n),
		SessionToken:    fmt.Sprintf("token-%d", p.n),
		SignerType:      credentials.SignatureV4,
	}, nil
}

// IsExpired always reports true so that every Get triggers a refresh.
func (p *rotatingProvider) IsExpired() bool {
	return true
}

type signedRequest struct {
	accessKeyID  string
	sessionToken string
}

func newRecordingUpstream(t *testing.T, record func(signedRequest)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		matches := regCred.FindStringSubmatch(r.Header.Get("Authorization"))
		if assert.Len(t, matches, 3, "unexpected Authorization header") {
			record(signedRequest{
				accessKeyID:  matches[1],
				sessionToken: r.Header.Get("X-Amz-Security-Token"),
			})
		}
		w.WriteHeader(http.StatusOK)
	}))
}

func newTestServer(t *testing.T, cfg Config, upstreamURL string, creds *credentials.Credentials) *Server {
	t.Helper()
	return &Server{
		logger: mlog.NewTestingLogger(t, os.Stderr),
		cfg:    cfg,
		getHostFn: func(_, _ string) string {
			return strings.TrimPrefix(upstreamURL, "http://")
		},
		client:  http.DefaultClient,
		creds:   creds,
		metrics: newMetrics(),
	}
}

func doRequest(t *testing.T, h http.HandlerFunc, bucket string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "http://example.com/"+bucket+"/foo", nil)
	w := httptest.NewRecorder()
	h(w, req)
	resp := w.Result()
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestHandlerSignsWithRefreshedRoleCredentials(t *testing.T) {
	cfg := Config{
		S3Settings: AmazonS3Settings{
			Region:   "us-east-1",
			Endpoint: "s3.dualstack.us-east-1.amazonaws.com",
			Scheme:   "http",
			Bucket:   "testbucket",
		},
	}

	var mu sync.Mutex
	var seen []signedRequest
	ts := newRecordingUpstream(t, func(sr signedRequest) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, sr)
	})
	defer ts.Close()

	s := newTestServer(t, cfg, ts.URL, credentials.New(&rotatingProvider{}))
	h := s.handler()

	doRequest(t, h, cfg.S3Settings.Bucket)
	doRequest(t, h, cfg.S3Settings.Bucket)

	require.Len(t, seen, 2)
	assert.Equal(t, signedRequest{accessKeyID: "ASIAROTATED1", sessionToken: "token-1"}, seen[0])
	// The second request must be signed with the refreshed key pair and the
	// matching session token, not the first key pair with the new token.
	assert.Equal(t, signedRequest{accessKeyID: "ASIAROTATED2", sessionToken: "token-2"}, seen[1])

	// Fetched credentials must never be written back into the configuration.
	assert.Equal(t, cfg, s.cfg)
}

func TestHandlerRoleCredentialsConcurrentRequests(t *testing.T) {
	cfg := Config{
		S3Settings: AmazonS3Settings{
			Region:   "us-east-1",
			Endpoint: "s3.dualstack.us-east-1.amazonaws.com",
			Scheme:   "http",
			Bucket:   "testbucket",
		},
	}

	var mu sync.Mutex
	var seen []signedRequest
	ts := newRecordingUpstream(t, func(sr signedRequest) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, sr)
	})
	defer ts.Close()

	s := newTestServer(t, cfg, ts.URL, credentials.New(&rotatingProvider{}))
	h := s.handler()

	const requests = 20
	var wg sync.WaitGroup
	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			doRequest(t, h, cfg.S3Settings.Bucket)
		}()
	}
	wg.Wait()

	require.Len(t, seen, requests)
	for _, sr := range seen {
		// Each request must carry a key ID and session token from the same set.
		suffix := strings.TrimPrefix(sr.accessKeyID, "ASIAROTATED")
		assert.Equal(t, "token-"+suffix, sr.sessionToken, "key ID and session token from different credential sets")
	}
	assert.Equal(t, cfg, s.cfg)
}

func TestHandlerStaticCredentials(t *testing.T) {
	cfg := Config{
		S3Settings: AmazonS3Settings{
			AccessKeyID:     "AKIASTATICKEY",
			SecretAccessKey: "static/secret",
			Region:          "us-east-1",
			Endpoint:        "s3.dualstack.us-east-1.amazonaws.com",
			Scheme:          "http",
			Bucket:          "testbucket",
		},
	}

	var mu sync.Mutex
	var seen []signedRequest
	ts := newRecordingUpstream(t, func(sr signedRequest) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, sr)
	})
	defer ts.Close()

	s := newTestServer(t, cfg, ts.URL, newCredentials(cfg.S3Settings))
	h := s.handler()

	doRequest(t, h, cfg.S3Settings.Bucket)
	doRequest(t, h, cfg.S3Settings.Bucket)

	require.Len(t, seen, 2)
	for _, sr := range seen {
		assert.Equal(t, signedRequest{accessKeyID: "AKIASTATICKEY"}, sr)
	}
	assert.Equal(t, cfg, s.cfg)
}

func TestNewCredentials(t *testing.T) {
	t.Run("static", func(t *testing.T) {
		settings := AmazonS3Settings{AccessKeyID: "AKIASTATICKEY", SecretAccessKey: "static/secret"}
		require.False(t, usesIAMRoleCredentials(settings))

		val, err := newCredentials(settings).Get()
		require.NoError(t, err)
		assert.Equal(t, "AKIASTATICKEY", val.AccessKeyID)
		assert.Equal(t, "static/secret", val.SecretAccessKey)
		assert.Empty(t, val.SessionToken)
	})

	t.Run("iam role when no key pair is configured", func(t *testing.T) {
		require.True(t, usesIAMRoleCredentials(AmazonS3Settings{Bucket: "testbucket"}))
	})
}

// TestIAMCredentialsUseWebIdentity pins the behaviour of the vendored minio-go
// IAM provider that bifrost relies on in role mode: with the environment
// injected by the EKS pod identity webhook (IRSA) it must call
// AssumeRoleWithWebIdentity with the projected service account token.
func TestIAMCredentialsUseWebIdentity(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("projected-sa-token"), 0o600))

	const roleARN = "arn:aws:iam::000000000000:role/test-role"
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", tokenFile)
	t.Setenv("AWS_ROLE_ARN", roleARN)

	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, r.ParseForm())
		assert.Equal(t, "AssumeRoleWithWebIdentity", r.Form.Get("Action"))
		assert.Equal(t, roleARN, r.Form.Get("RoleArn"))
		assert.Equal(t, "projected-sa-token", r.Form.Get("WebIdentityToken"))

		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprintf(w, `<AssumeRoleWithWebIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleWithWebIdentityResult>
    <Credentials>
      <AccessKeyId>ASIAWEBIDENTITY</AccessKeyId>
      <SecretAccessKey>web-identity-secret</SecretAccessKey>
      <SessionToken>web-identity-token</SessionToken>
      <Expiration>%s</Expiration>
    </Credentials>
  </AssumeRoleWithWebIdentityResult>
</AssumeRoleWithWebIdentityResponse>`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	}))
	defer sts.Close()

	val, err := credentials.NewIAM(sts.URL).Get()
	require.NoError(t, err)
	assert.Equal(t, "ASIAWEBIDENTITY", val.AccessKeyID)
	assert.Equal(t, "web-identity-secret", val.SecretAccessKey)
	assert.Equal(t, "web-identity-token", val.SessionToken)
}
