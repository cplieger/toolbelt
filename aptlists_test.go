package toolbelt

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// newContainer is an index in a container without package lists, whose apt-get behaves as
// apt 3.0.3 does: without a network ("offline") it ends with 0 and leaves its lock file
// alone. It waits for the file "gate" when gated. The function counts its updates.
func newContainer(t *testing.T, gated bool) (*aptIndex, *aptStub, func() int) {
	t.Helper()
	fakeRoot(t)
	s := stubApt(t)
	dir := aptListsDir
	aptListsDir = t.TempDir()
	d, gate := s.dir+"/", ""
	if gated {
		gate = "while [ ! -e " + d + "gate ]; do sleep 0.02; done\n"
	}
	script := "#!/bin/sh\ntrap 'echo stopped >> " + s.log + "; exit 130' INT TERM\necho \"apt-get $*\" >> " + s.log + "\n" + gate +
		"touch " + aptListsDir + "/lock\n[ -e " + d + "broken ] && exit 100\n[ -e " + d + "offline ] && exit 0\n" +
		"touch " + aptListsDir + "/deb.debian.org_debian_dists_trixie_main_binary-amd64_Packages.lz4\n"
	if err := os.WriteFile(d+"apt-get", []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a := newAptIndex(slog.New(slog.DiscardHandler))
	t.Cleanup(func() {
		a.stop()
		a.wait()
		aptListsDir = dir
	})
	return a, s, func() int {
		n := 0
		for _, line := range s.lines(t) {
			if line == "apt-get -qq update" {
				n++
			}
		}
		return n
	}
}

// The network is not there yet when the app starts. Once it is, a Debian package can be
// installed without another start.
func TestAptLists_AFailedUpdateIsTriedAgain(t *testing.T) {
	for _, how := range []string{"offline", "broken"} {
		t.Run(how, func(t *testing.T) { failsThenWorks(t, how) })
	}
}

func failsThenWorks(t *testing.T, how string) {
	t.Helper()
	a, s, updates := newContainer(t, false)
	s.set(t, how)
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
	s.clear(t, how)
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
	a, s, updates := newContainer(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := a.ensureLists(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("ensureLists of a caller with no time = %v, want that its time is over", err)
	}
	s.open(t, "gate")
	if err := a.ensureLists(t.Context()); err != nil {
		t.Errorf("ensureLists of the next caller = %v, want the update that went on", err)
	}
	if n := updates(); n != 1 {
		t.Errorf("%d updates, want the one", n)
	}
	if got := s.lines(t); slices.Contains(got, "stopped") {
		t.Errorf("the update was stopped: %v", got)
	}
}

// An add over HTTP waits for 45 seconds (httpapi). A slow mirror is no mistake of the
// person who adds, and the next try finds the list.
func TestLatest_ASlowDebianMirrorIsUpstreamsFault(t *testing.T) {
	a, s, _ := newContainer(t, true)
	v := newTestVersionResolver(nil)
	v.aptIdx = a
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if got, err := v.Latest(ctx, &Tool{Source: "apt:jq"}, nil); !errors.Is(err, ErrUpstream) {
		t.Errorf("Latest = %q, %v, want ErrUpstream", got, err)
	}
	s.open(t, "gate")
	if got, err := v.Latest(t.Context(), &Tool{Source: "apt:jq"}, nil); err != nil || got != aptStubCandidate {
		t.Errorf("Latest at the next try = %q, %v, want %s", got, err, aptStubCandidate)
	}
}

func TestLatest_ADebianPackageWithoutANetworkSaysSo(t *testing.T) {
	a, s, _ := newContainer(t, false)
	var log lockedBuffer
	a.log = slog.New(slog.NewTextHandler(&log, nil))
	s.set(t, "offline")
	if err := os.WriteFile(filepath.Join(s.dir, "apt-cache"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { // as apt 3.0.3 without lists
		t.Fatal(err)
	}
	v := newTestVersionResolver(nil)
	v.aptIdx = a
	got, err := v.Latest(t.Context(), &Tool{Source: "apt:jq"}, nil)
	if !errors.Is(err, ErrUpstream) || !strings.Contains(err.Error(), "could not be fetched") {
		t.Errorf("Latest = %q, %v, want ErrUpstream that names the list", got, err)
	}
	wantLogged(t, &log, `reason="apt-get update fetched no package list, as without a network"`)
}

// An image that was built with an update and a cleanup of the lists can keep the lock file.
func TestAptListsOnDisk(t *testing.T) {
	dir := aptListsDir
	t.Cleanup(func() { aptListsDir = dir })
	for name, want := range map[string]bool{
		"lock": false, "partial/x": false, "deb.debian.org_debian_dists_trixie_InRelease": false,
		"deb.debian.org_debian_dists_trixie_main_binary-amd64_Packages": true, "_srv_repo_._Packages.lz4": true,
	} {
		aptListsDir = t.TempDir()
		if err := errors.Join(os.MkdirAll(aptListsDir+"/partial", 0o700), os.WriteFile(aptListsDir+"/"+name, nil, 0o600)); err != nil {
			t.Fatal(err)
		}
		if got := aptListsOnDisk(); got != want {
			t.Errorf("aptListsOnDisk with %s alone = %v, want %v", name, got, want)
		}
	}
}
