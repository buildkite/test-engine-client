package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// FetchDependencyKeys returns an empty slice only when the suite has no matching records.
func (c *Client) FetchDependencyKeys(ctx context.Context, suiteSlug, variant, locationPrefix string) ([]string, error) {
	endpoint := fmt.Sprintf("%s/v2/analytics/organizations/%s/suites/%s/dependency_map/keys",
		strings.TrimRight(c.ServerBaseURL, "/"), url.PathEscape(c.OrganizationSlug), url.PathEscape(suiteSlug))
	query := url.Values{}
	if variant != "" {
		query.Set("variant", variant)
	}
	if locationPrefix != "" {
		query.Set("location_prefix", locationPrefix)
	}
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}

	var result struct {
		Keys []string `json:"keys"`
	}
	_, err := c.doJSONWithRetry(ctx, httpRequest{Method: http.MethodGet, URL: endpoint}, &result)
	if err != nil {
		return nil, fmt.Errorf("fetching dependency keys: %w", err)
	}
	// JSON null in a string slice decodes as an empty string.
	if result.Keys == nil || slices.Contains(result.Keys, "") {
		return nil, errors.New("invalid dependency keys response: expected an array of non-empty keys")
	}
	return result.Keys, nil
}
