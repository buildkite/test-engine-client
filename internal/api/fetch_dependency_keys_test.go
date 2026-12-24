package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFetchDependencyKeysErrors(t *testing.T) {
	original := retryTimeout
	retryTimeout = 100 * time.Millisecond
	t.Cleanup(func() { retryTimeout = original })

	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"unavailable", 503, `{"keys":[]}`},
		{"not found", 404, `{"message":"not found"}`},
		{"empty body", 200, ""},
		{"malformed", 200, `{"keys":[]`},
		{"missing keys", 200, `{}`},
		{"null keys", 200, `{"keys":null}`},
		{"null entry", 200, `{"keys":["file:a",null]}`},
		{"wrong type", 200, `{"keys":[42]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			client := NewClient(ClientConfig{ServerBaseURL: server.URL, OrganizationSlug: "org"})
			keys, err := client.FetchDependencyKeys(t.Context(), "suite", "", "")
			require.Error(t, err)
			assert.Nil(t, keys)
		})
	}
}
