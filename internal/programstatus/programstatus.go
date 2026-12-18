// Package programstatus sends OSC 7501 program status reports, which tell a
// terminal what bktest is doing: working, done, failed, or stopped.
//
// Each run of bktest reports one record, such as bktest/run/<id>, rather than the
// root record, so that a test runner reporting its own status in the same
// terminal doesn't replace bktest's.
//
// See https://www.superlogical.com/rex/docs/build/program-status
package programstatus

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/buildkite/osc7501"
	"golang.org/x/term"
)

// App identifies bktest in its reports.
const App = "bktest"

// Reporter reports the status of one record. Reporting is best-effort, so its
// methods don't return errors. A nil Reporter does nothing.
type Reporter struct {
	mu       sync.Mutex
	r        *osc7501.Reporter
	id       string
	testRun  bool
	finished bool
}

// New gives each test run a unique record so a later run in the same job
// can't replace its failures. Collectors use this record as their parent.
func New(w io.Writer, id string) *Reporter {
	r := &Reporter{r: osc7501.NewReporter(w, App), id: id}
	switch id {
	case "bktest/run", "bktest/pool/run", "bktest/pool/exec", "bktest/pool/consume":
		var nonce [16]byte
		rand.Read(nonce[:])
		r.id += "/" + hex.EncodeToString(nonce[:])
		r.testRun = true
	}
	return r
}

// FromEnvironment returns a Reporter for the record id that writes to stderr
// if reports are enabled, or nil if they are not.
func FromEnvironment(id string) *Reporter {
	if !Enabled(os.LookupEnv, term.IsTerminal(int(os.Stderr.Fd()))) {
		return nil
	}
	return New(os.Stderr, id)
}

// Enabled reports whether to send reports, using the same rules as the
// Buildkite agent and CLI. BUILDKITE_PROGRAM_STATUS turns reports on or off
// when it's set to a boolean. Otherwise, they're only sent to a terminal,
// outside CI: Buildkite agents run jobs in a PTY, so a terminal check alone
// would put these sequences in job logs.
func Enabled(lookupEnv func(string) (string, bool), isTerminal bool) bool {
	if v, ok := lookupEnv("BUILDKITE_PROGRAM_STATUS"); ok {
		if enabled, err := strconv.ParseBool(v); err == nil {
			return enabled
		}
	}
	for _, name := range []string{"CI", "BUILDKITE"} {
		if v, _ := lookupEnv(name); v != "" {
			return false
		}
	}
	termType, _ := lookupEnv("TERM")
	return isTerminal && termType != "dumb"
}

// Working reports the record as running, with msg saying what it's doing.
// It does nothing once the record has finished.
func (r *Reporter) Working(msg string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.finished {
		_ = r.r.Report(osc7501.Report{State: osc7501.StateWorking, ID: r.id, Progress: -1, Msg: msg})
	}
}

// Finish reports the record as done with msg if err is nil, and failed
// otherwise, with msg or, if it's empty, a one-line summary of err. Only the
// first of Finish and Interrupted reports, so the code that knows the most
// about an outcome can finish the record before its callers do.
func (r *Reporter) Finish(err error, msg string) {
	rep := osc7501.Report{State: osc7501.StateDone, Msg: msg}
	if err != nil {
		rep.State = osc7501.StateError
		if msg == "" {
			rep.Msg = Summary(err)
		}
	}
	r.finish(rep, false)
}

// Interrupted reports the record as idle, because the user stopped it. Only
// the first of Finish and Interrupted reports.
func (r *Reporter) Interrupted() {
	r.finish(osc7501.Report{State: osc7501.StateIdle}, false)
}

func (r *Reporter) finish(rep osc7501.Report, onFailedTest bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished {
		return
	}
	r.finished = true
	if rep.State == osc7501.StateError && r.testRun && !onFailedTest {
		// Idle resets the working range without clearing collector errors.
		_ = r.r.Idle(r.id)
	}
	rep.ID, rep.Progress = r.id, -1
	_ = r.r.Report(rep)
}

var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

// Summary returns err's message on one line, without terminal colors.
func Summary(err error) string {
	return strings.Join(strings.Fields(ansiEscape.ReplaceAllString(err.Error(), "")), " ")
}

var std *Reporter

// Init sets the record that Working and Finish report, if reports are
// enabled. Call it once, before running a command.
func Init(id string) {
	std = FromEnvironment(id)
	if std != nil && std.testRun {
		_ = os.Setenv("BKTEST_PROGRAM_STATUS_PARENT_ID", std.id)
	}
}

// FailedTests ends the working range on the last failed test, before its
// newline. The job log clips the range to the start of the failure group.
func FailedTests(msg string) {
	std.finish(osc7501.Report{State: osc7501.StateError, Msg: msg}, true)
}

// Working reports bktest's record as running. See Reporter.Working.
func Working(msg string) {
	std.Working(msg)
}

// Finish reports how bktest's record ended. See Reporter.Finish.
func Finish(err error, msg string) {
	std.Finish(err, msg)
}

// Interrupted reports bktest's record as stopped by the user. See
// Reporter.Interrupted.
func Interrupted() {
	std.Interrupted()
}
