package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/buildkite/roko"
)

// UploadDependencies sends one gzip member. Test Engine merges the copies that a retry can store.
// It doesn't use doWithRetry, which drops the reason that the server gives for a 5xx.
func (c *Client) UploadDependencies(ctx context.Context, token string, body []byte) error {
	r := roko.NewRetrier(roko.WithMaxAttempts(3), roko.WithStrategy(roko.ExponentialSubsecond(initialDelay)), roko.WithJitter())
	var err error
	_ = r.DoWithContext(ctx, func(r *roko.Retrier) error {
		var retry bool
		if retry, err = c.postDependencies(ctx, token, body); !retry {
			r.Break()
		}
		return err
	})
	return err
}

func (c *Client) postDependencies(ctx context.Context, token string, body []byte) (retry bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	url := strings.TrimRight(c.UploadBaseURL, "/") + "/v1/dependencies"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/x-ndjson")
	req.Header.Set("Content-Encoding", "gzip")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		var certErr *tls.CertificateVerificationError
		return !errors.As(err, &certErr), err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusAccepted {
		return false, nil
	}
	var refusal struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&refusal)
	msg := "dependency upload returned " + resp.Status
	if refusal.Message != "" {
		msg += ": " + refusal.Message
	}
	if refusal.Code != "" {
		msg += " (" + refusal.Code + ")"
	}
	return resp.StatusCode >= 500, errors.New(msg)
}
