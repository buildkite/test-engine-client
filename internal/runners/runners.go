// Package runners lists bktest's built-in runners. Each is a runner plugin
// handler in a subpackage, called directly in this process.
package runners

import (
	"github.com/buildkite/test-engine-client/v3/internal/runnerplugin"
	"github.com/buildkite/test-engine-client/v3/internal/runners/cucumber"
	"github.com/buildkite/test-engine-client/v3/internal/runners/custom"
	"github.com/buildkite/test-engine-client/v3/internal/runners/cypress"
	"github.com/buildkite/test-engine-client/v3/internal/runners/gotest"
	"github.com/buildkite/test-engine-client/v3/internal/runners/jest"
	"github.com/buildkite/test-engine-client/v3/internal/runners/playwright"
	"github.com/buildkite/test-engine-client/v3/internal/runners/pytest"
	"github.com/buildkite/test-engine-client/v3/internal/runners/rspec"
	"github.com/buildkite/test-engine-client/v3/internal/runners/vitest"
)

// Builtin maps each built-in runner's name, as given to --test-runner, to
// its handler constructor.
var Builtin = map[string]func() runnerplugin.Handler{
	"cucumber":   cucumber.New,
	"custom":     custom.New,
	"cypress":    cypress.New,
	"gotest":     gotest.New,
	"jest":       jest.New,
	"playwright": playwright.New,
	"pytest":     pytest.New,
	"rspec":      rspec.New,
	"vitest":     vitest.New,
}
