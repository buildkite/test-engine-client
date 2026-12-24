// Package runners lists bktest's built-in runners. Each is a runner plugin
// handler in a subpackage, called directly in this process.
package runners

import (
	"slices"
	"strings"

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

func PoolSupport(name string) runnerplugin.PoolSupport {
	if newHandler := Builtin[name]; newHandler != nil {
		if h, ok := newHandler().(runnerplugin.PoolRunner); ok {
			return h.PoolSupport()
		}
	}
	return runnerplugin.PoolSupport{}
}

// PoolRunnerNames builds CLI diagnostics from the capabilities used for
// validation. List persistent-only runners first, as in pool plan.
func PoolRunnerNames(include func(runnerplugin.PoolSupport) bool) string {
	var workers, commands []string
	for name := range Builtin {
		p := PoolSupport(name)
		if !include(p) {
			continue
		}
		if p.Command {
			commands = append(commands, name)
		} else if p.Persistent {
			workers = append(workers, name)
		}
	}
	slices.Sort(workers)
	slices.Sort(commands)
	names := append(workers, commands...)
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}
