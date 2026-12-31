package toolbelt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/cplieger/go/keyenc"
	"github.com/cplieger/toolbelt/v3/internal/errtext"
	"github.com/cplieger/toolbelt/v3/internal/verdict"
)

// A version that does not start here never stays in use while an older one that
// did can be had. A download is checked before it replaces the old version. A
// package manager installs over it, so there the old version is installed again.

// refusedRetry is how long an update of all tools passes over a version that
// failed its check here. The tool would else be taken away and brought back at
// every start, and a fault of this host can be gone after a while.
const refusedRetry = 7 * day

// errCheckFailed marks a version that was installed or staged and did not pass
// its install check.
var errCheckFailed = errors.New("the version failed its install check")

// checkError is err, a version's failed install check.
type checkError struct{ error }

func (e checkError) Unwrap() []error { return []error{e.error, errCheckFailed} }

// LogValue keeps what the program printed out of the log, as outputError does.
func (e checkError) LogValue() slog.Value { return slog.AnyValue(loggedReason(e.error)) }

// predecessor is the working version of the same source that a package manager's
// install of t is about to write over, zero for none and for every other source.
// One that was noted before, by an install that never came to its check, still
// stands: what is on disk by now can be either.
func (e *Engine) predecessor(ctx context.Context, name string, t *Tool, st *ToolStatus) ReplacedVersion {
	switch sourceKind(t.Source) {
	case SourceNpm, SourcePip, SourceCargo, SourceGo:
	default:
		return ReplacedVersion{}
	}
	if !st.sameSource(t) {
		return ReplacedVersion{}
	}
	if st.Replaced.Version != "" {
		return st.Replaced
	}
	if st.InstalledVersion == "" {
		return ReplacedVersion{}
	}
	old := *t
	old.Version, old.Python, old.AllowScripts = st.InstalledVersion, st.Python, st.AllowScripts
	answer := e.probeTool(ctx, name, &old, st)
	if !answer.OK {
		return ReplacedVersion{}
	}
	return ReplacedVersion{Version: old.Version, Python: old.Python, AllowScripts: old.AllowScripts, Answered: answer.exit == 0 && answer.Mode != probeModePresence}
}

// noteReplaced is the predecessor of an install of t, written to the state file
// before that install starts. The way back to it, or a repair of it, has none.
func (e *Engine) noteReplaced(ctx context.Context, name string, t *Tool, st *ToolStatus) (ReplacedVersion, error) {
	before := e.predecessor(ctx, name, t, st)
	if before.Version == "" || before.is(t) {
		return ReplacedVersion{}, nil
	}
	if before == st.Replaced {
		return before, nil
	}
	return before, e.store.setToolStatus(name, func(s *ToolStatus) { s.Replaced = before })
}

// sameSource reports whether what is installed came from t's source. A row
// recorded before the field existed does not say.
func (s *ToolStatus) sameSource(t *Tool) bool { return s.Source == "" || s.Source == t.Source }

// recorded reports whether the last install recorded is the one t asks for.
func (s *ToolStatus) recorded(t *Tool) bool {
	return s.sameSource(t) && s.InstalledVersion == t.Version && s.Python == t.Python && s.AllowScripts == t.AllowScripts
}

// unproven reports an install that wrote over a working version and was stopped
// before its check. Where the replaced one is still on record, either of the two
// can be on disk.
func (s *ToolStatus) unproven() bool { return s.Replaced.Version != "" }

// is reports whether t asks for p. Its scripts do not count: the way back runs
// none that the person forbids.
func (p ReplacedVersion) is(t *Tool) bool { return p.Version == t.Version && p.Python == t.Python }

// prove checks the version t just got, and brings before, the one it replaced,
// back when it does not work.
func (e *Engine) prove(ctx context.Context, name string, t *Tool, before ReplacedVersion, output func(string)) error {
	err := e.verifyInstalled(ctx, name, t, before, output)
	if before.Version != "" && checkFailed(err) {
		return e.takeBack(ctx, name, t, before, err, output)
	}
	return err
}

// crashed grades v, the answer of the version that replaced p: an error status
// that names no unknown argument is a crash where p answered without one.
func (p ReplacedVersion) crashed(v *probeVerdict) bool {
	return p.Answered && v.OK && v.exit != 0 && !v.refused
}

// takeBack installs p again after t failed with cause, and returns the job's
// error, which says both. The row goes back first, so that whatever stops the way
// back, the next reconcile goes on with it. A row that asks for something else by
// now is left to the job of that change. Install scripts run only where the person
// allows them now.
func (e *Engine) takeBack(ctx context.Context, name string, t *Tool, p ReplacedVersion, cause error, output func(string)) error {
	back := *t
	back.Version, back.Python, back.AllowScripts = p.Version, p.Python, p.AllowScripts && t.AllowScripts
	old := &back
	if !e.refuse(name, t, p) {
		return cause
	}
	output(fmt.Sprintf("installing %s %s again, since %s does not work", name, versionText(old), versionText(t)))
	err := e.reinstall(ctx, name, old, output)
	if end := ctx.Err(); end != nil {
		return end
	}
	if err != nil {
		return e.noteFailure(name, fmt.Errorf("%w. %s could not be installed again either: %w. The next start tries it again, and so does an install of this tool",
			cause, versionText(old), err))
	}
	return e.noteFailure(name, staysInUse(cause, versionText(old)))
}

func staysInUse(cause error, version string) error {
	return fmt.Errorf("%w; %s stays in use", cause, version)
}

// versionText names t's version, with the Python it asks for.
func versionText(t *Tool) string {
	if t.Python == "" {
		return t.Version
	}
	return t.Version + " on Python " + t.Python
}

func (e *Engine) reinstall(ctx context.Context, name string, old *Tool, output func(string)) error {
	state, err := e.store.State()
	if err != nil {
		return err
	}
	st := state.Tools[name]
	e.inst.cutoff = func(ctx context.Context) (time.Time, error) { return e.dependencyCutoff(ctx, old) }
	res, err := e.inst.install(ctx, name, old, nil, &st)
	if err != nil {
		return err
	}
	if err := e.commitInstall(name, old, &res); err != nil {
		return err
	}
	e.inst.retireLinks(name, st.Bins, res.bins)
	return e.verifyInstalled(ctx, name, old, ReplacedVersion{}, output)
}

// refuse writes p, the version that stays in use, back onto the row that asked for
// t, a pinned one too, and notes t's version as refused. It returns false when the
// row is another one by now or a file could not be written. The record names p from here
// on, and with the note about it says that either version can be on disk.
func (e *Engine) refuse(name string, t *Tool, p ReplacedVersion) bool {
	written := false
	err := e.store.MutateManifest(func(m *Manifest) error {
		if cur, ok := m.Tools[name]; ok && !cur.Disabled && refusalOf(&cur) == refusalOf(t) {
			cur.Version, cur.Python, written = p.Version, p.Python, true
			m.Tools[name] = cur
		}
		return nil
	})
	if err != nil {
		e.log.Error("tools.list.version_not_recorded", "detail", "The version to go back to could not be written to tools.json.", "tool", name, "version", p.Version, "reason", err)
		return false
	}
	if err := e.store.setToolStatus(name, func(s *ToolStatus) {
		s.Refused = RefusedVersion{At: time.Now().UTC(), Choice: refusalOf(t)}
		if written {
			s.InstalledVersion, s.Python = p.Version, p.Python
		}
	}); err != nil {
		e.log.Error("tools.refusal.not_recorded", "detail", "That a version failed its check could not be saved, so a later update may try it again.", "tool", name, "reason", err)
		return false
	}
	return written
}

// installFailed records err, a failed install of t over st, and returns the
// job's error, which names the version in use. A new version refused by its check
// leaves the row at the one before it. A kept one that stands in changes no row.
func (e *Engine) installFailed(ctx context.Context, name string, t *Tool, st *ToolStatus, err error, output func(string)) error {
	refused := checkFailed(err) && st.InstalledVersion != "" && st.InstalledVersion != t.Version && st.sameSource(t)
	if refused {
		e.refuse(name, t, ReplacedVersion{Version: st.InstalledVersion, Python: st.Python})
	}
	back := e.fallBack(ctx, name, t, st, output)
	if back == t.Version {
		// It was whole on disk, and only its link was at fault.
		return nil
	}
	if back != "" || refused {
		err = staysInUse(err, cmp.Or(back, st.InstalledVersion))
	}
	return e.noteFailure(name, err)
}

func (e *Engine) noteFailure(name string, cause error) error {
	if serr := e.recordFailure(name, cause); serr != nil {
		e.log.Error("tools.failure.not_recorded", "detail", "Why a tool could not be installed could not be saved.", "what", "install", "tool", name, "reason", serr)
	}
	return cause
}

// refusalOf names what was refused: t's version with every choice of the
// person that can make it work after all.
func refusalOf(t *Tool) string {
	return keyenc.Join(append([]string{t.Source, t.Version, t.Python, strconv.FormatBool(t.AllowScripts), t.Probe}, t.VersionArgs...)...)
}

// refusedUntil is until when an update of all tools passes over version for
// t's row, zero when it does not.
func (s *ToolStatus) refusedUntil(t *Tool, version string, now time.Time) time.Time {
	wanted := *t
	wanted.Version = version
	until := s.Refused.At.Add(refusedRetry)
	if s.Refused.Choice != refusalOf(&wanted) || !now.Before(until) {
		return time.Time{}
	}
	return until
}

// passesOver reports, and tells output, that an update of all tools leaves
// version alone because it failed its check here. A person who asks for the one
// tool (explicit) gets it tried.
func (e *Engine) passesOver(name string, t *Tool, version string, explicit bool, output func(string)) (bool, error) {
	if explicit {
		return false, nil
	}
	state, err := e.store.State()
	if err != nil {
		return false, err
	}
	st := state.Tools[name]
	until := st.refusedUntil(t, version, time.Now())
	if until.IsZero() {
		return false, nil
	}
	output(fmt.Sprintf("%s: %s was not taken here on %s, for the reason its row gives, so %s stays. It is tried again after %s, or at once when you update this tool alone",
		name, version, st.Refused.At.UTC().Format(time.DateOnly), t.Version, until.UTC().Format(time.DateOnly)))
	return true, nil
}

// leavesAlone reports, and tells output, that an update does not write version
// onto name's row: it failed here before, or cannot be installed. lookup is a
// failed version check, err a store's failure.
func (e *Engine) leavesAlone(ctx context.Context, name string, t *Tool, version string, explicit bool, output func(string)) (leave bool, lookup, err error) {
	if over, err := e.passesOver(name, t, version, explicit, output); over || err != nil {
		return over, nil, err
	}
	reason, lookup := e.candidateUninstallable(ctx, name, t, version)
	switch {
	case lookup != nil:
		output(fmt.Sprintf("%s: version check failed: %s", name, errtext.Plain(lookup)))
	case reason != "":
		output(reason)
	default:
		return false, nil, nil
	}
	return true, lookup, nil
}

// checkFailed reports whether err is, or holds, a version's failed check.
func checkFailed(err error) bool { return verdict.Is(err, errCheckFailed) }
