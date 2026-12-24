package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/buildkite/test-engine-client/v3/internal/plan"
)

type TestPlanParamsTest struct {
	Files     []TestPlanFile           `json:"files,omitempty"`
	Examples  []TestPlanExample        `json:"examples,omitempty"`
	Selectors []TestPlanParamsSelector `json:"selectors,omitempty"`
}

type TestPlanFile struct {
	Path string `json:"path"`
}

type TestPlanExample struct {
	Format     plan.TestCaseFormat `json:"format,omitempty"`
	Identifier string              `json:"identifier,omitempty"`
	Name       string              `json:"name,omitempty"`
	Path       string              `json:"path"`
	Scope      string              `json:"scope,omitempty"`
}

type TestPlanParamsSelector struct {
	Value string `json:"value"`
}

type SelectionParams struct {
	Strategy string            `json:"strategy"`
	Params   map[string]string `json:"params,omitempty"`
}

type DependencyMapParams struct {
	Fingerprints map[string]string `json:"fingerprints"`
}

// TestPlanParams represents the config params sent when fetching a test plan.
type TestPlanParams struct {
	Runner         string               `json:"runner"`
	Identifier     string               `json:"identifier"`
	Parallelism    int                  `json:"parallelism"`
	MaxParallelism int                  `json:"max_parallelism,omitempty"`
	TargetTime     float64              `json:"target_time,omitempty"`
	Branch         string               `json:"branch"`
	LocationPrefix string               `json:"location_prefix,omitempty"`
	Tests          TestPlanParamsTest   `json:"tests"`
	Selection      *SelectionParams     `json:"selection,omitempty"`
	DependencyMap  *DependencyMapParams `json:"dependency_map,omitempty"`
	Metadata       map[string]string    `json:"metadata,omitempty"`
}

// CreateTestPlanRaw returns the decoded plan and the server's unmodified JSON response.
// ErrRetryTimeout is returned if the client failed to communicate with the server after exceeding the retry limit.
func (c Client) CreateTestPlanRaw(ctx context.Context, suiteSlug string, params TestPlanParams) (plan.TestPlan, json.RawMessage, error) {
	postURL := fmt.Sprintf("%s/v2/analytics/organizations/%s/suites/%s/test_plan", c.ServerBaseURL, c.OrganizationSlug, suiteSlug)

	return c.requestPlan(ctx, httpRequest{
		Method: http.MethodPost,
		URL:    postURL,
		Body:   params,
	})
}

// ErrInvalidPlan distinguishes an undecodable HTTP 200 plan from an HTTP error body.
var ErrInvalidPlan = errors.New("parsing test plan")

func (c Client) requestPlan(ctx context.Context, req httpRequest) (plan.TestPlan, json.RawMessage, error) {
	var raw json.RawMessage
	resp, err := c.doJSONWithRetry(ctx, req, &raw)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusOK {
			err = fmt.Errorf("%w: %w", ErrInvalidPlan, err)
		}
		return plan.TestPlan{}, nil, err
	}

	var testPlan plan.TestPlan
	// Match doJSONWithRetry: an empty successful response leaves a zero plan,
	// allowing run to use its existing empty-plan fallback.
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &testPlan); err != nil {
			return plan.TestPlan{}, nil, fmt.Errorf("%w: %w", ErrInvalidPlan, err)
		}
	}

	return testPlan, raw, nil
}
