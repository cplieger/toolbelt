package toolbelt

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"
)

// newContainer is an index in a container without package lists. Its updates are the
// lines of the returned function.
func newContainer(t *testing.T, gated ...string) (*aptIndex, *aptStub, func() int) {
	t.Helper()
	fakeRoot(t)
	s := stubApt(t, gated...)
	dir := aptListsDir
	aptListsDir = t.TempDir()
	a := newAptIndex(slog.New(slog.DiscardHandler))
	t.Cleanup(func() {
		a.stop()
		a.wait()
		aptListsDir = dir
	})
	return a, s, func() int {
		data, err := os.ReadFile(s.log)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return strings.Count(string(data), "apt-get -qq update\n")
	}
}

// The network is not there yet when the app starts. Once it is, a Debian package can be
// installed without another start.
func TestAptLists_AFailedUpdateIsTriedAgain(t *testing.T) {
	a, s, updates := newContainer(t)
	s.set(t, "get-fail")
	for range 2 { // two keys pressed in a search
		if err := a.ensureLists(t.Context()); err == nil {
			t.Error("ensureLists = nil although apt-get update failed")
		}
	}
	if n := updates(); n != 1 {
		t.Errorf("%d updates within a minute of a failed one, want 1", n)
	}
	again := aptUpdateAgain
	aptUpdateAgain = 0
	t.Cleanup(func() { aptUpdateAgain = again })
	s.clear(t, "get-fail")
	for range 2 {
		if err := a.ensureLists(t.Context()); err != nil {
			t.Errorf("ensureLists with the network back = %v", err)
		}
	}
	if n := updates(); n != 2 {
		t.Errorf("%d updates, want one more and none after it worked", n)
	}
}

func TestAptLists_WhoGivesUpDoesNotEndTheUpdate(t *testing.T) {
	a, s, updates := newContainer(t, "-qq")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := a.ensureLists(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("ensureLists of a caller with no time = %v, want that its time is over", err)
	}
	s.open(t, "-qq")
	if err := a.ensureLists(t.Context()); err != nil {
		t.Errorf("ensureLists of the next caller = %v, want the update that went on", err)
	}
	if n := updates(); n != 1 {
		t.Errorf("%d updates, want the one", n)
	}
	if data, _ := os.ReadFile(s.log); strings.Contains(string(data), "apt-get-int") || strings.Contains(string(data), "apt-get-term") {
		t.Errorf("the update was stopped: %s", data)
	}
}

// An add over HTTP waits for 45 seconds (httpapi). A slow mirror is no mistake of the
// person who adds, and the next try finds the list.
func TestLatest_ASlowDebianMirrorIsUpstreamsFault(t *testing.T) {
	a, s, _ := newContainer(t, "-qq")
	v := newTestVersionResolver(nil)
	v.aptIdx = a
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if got, err := v.Latest(ctx, &Tool{Source: "apt:jq"}, nil); !errors.Is(err, ErrUpstream) {
		t.Errorf("Latest = %q, %v, want ErrUpstream", got, err)
	}
	s.open(t, "-qq")
	if got, err := v.Latest(t.Context(), &Tool{Source: "apt:jq"}, nil); err != nil || got != aptStubCandidate {
		t.Errorf("Latest at the next try = %q, %v, want %s", got, err, aptStubCandidate)
	}
}
