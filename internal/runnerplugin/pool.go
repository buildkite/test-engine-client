package runnerplugin

import "strings"

type PoolSupport struct {
	Command, Persistent               bool
	ReportFormats                     []string
	RequiresResultPath                bool
	PlanSplitError, CommandSplitError string
	CommandError                      func(command string, persistent bool) string
}

// Match describes one candidate. Only the host knows whether it is unique.
type Match int

const (
	NoMatch Match = iota
	DirectMatch
	// RelatedMatch counts toward the same attempt but doesn't satisfy the retry.
	RelatedMatch
)

// BatchMatcher provides the common selector rules. Handlers can override
// either method without changing how the host accounts for a batch.
type BatchMatcher struct{}

func (test BatchTest) Key() string {
	c := test.TestCase
	if c.Identifier != "" {
		return c.Identifier
	}
	if c.Scope != "" || c.Name != "" {
		return strings.Join([]string{test.Selector, c.Scope, c.Name}, "\x00")
	}
	if c.Path != "" {
		return c.Path
	}
	return test.Location
}

func (BatchMatcher) MatchesFile(d TestCase, file string) bool {
	target := d.Path
	if d.Format == FormatSelector {
		target = d.Value
	}
	return strings.TrimPrefix(target, "./") == file
}

func (BatchMatcher) MatchTest(d TestCase, test BatchTest, retry bool) Match {
	c := test.TestCase
	if d.Format == FormatExample && (d.Scope != "" || d.Name != "") {
		// Runners without IDs can repeat a name across files.
		if d.Scope == c.Scope && d.Name == c.Name && (c.Identifier != "" || d.Path == "" || d.Path == c.Path) {
			return DirectMatch
		}
		return NoMatch
	}
	target := d.Path
	if d.Format == FormatExample && d.Identifier != "" {
		target = d.Identifier
	} else if d.Format == FormatSelector {
		target = d.Value
	}
	target = strings.TrimPrefix(target, "./")
	if target != "" && ((d.Format != FormatExample && target == test.Selector) || target == c.Identifier || target == c.Path || target == test.Location) {
		return DirectMatch
	}
	return NoMatch
}
