package toolbelt

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// newContainer is an index in a container without package lists, whose apt-get behaves as
// apt 2.4.15 to 3.0.4 do: where it reaches no server ("offline") or only some ("part"), it
// ends with 0, and with 100 by the option for it. It leaves its lock file in any case. It
// waits for the file "gate" when gated. The function counts its updates.
func newContainer(t *testing.T, gated bool) (*aptIndex, *aptStub, func() int) {
	t.Helper()
	fakeRoot(t)
	s := stubApt(t)
	dir := aptListsDir
	aptListsDir = t.TempDir()
	d, lists, gate := s.dir+"/", aptListsDir+"/deb.debian.org_", ""
	if gated {
		gate = "while [ ! -e " + d + "gate ]; do sleep 0.02; done\n"
	}
	scripts := map[string]string{
		"apt-get": "trap 'echo stopped >> " + s.log + "; exit 130' INT TERM\necho \"apt-get $*\" >> " + s.log + "\n" + gate +
			"touch " + aptListsDir + "/lock\nmissing=0; case \"$*\" in *APT::Update::Error-Mode=any*) missing=100;; esac\n" +
			"[ -e " + d + "broken ] && exit 100\n[ -e " + d + "offline ] && exit $missing\n" +
			"touch " + lists + "debian-security_Packages.lz4\n[ -e " + d + "part ] && exit $missing\ntouch " + lists + "debian_Packages.lz4\n[ -e " + d + "third ] && exit $missing\nexit 0\n",
		"apt-cache": "[ -e " + lists + "debian-security_Packages.lz4 ] && printf 'Package: openssl\\n\\n'\n" +
			"[ -e " + lists + "debian_Packages.lz4 ] || exit 0\n" +
			"case \"$1\" in dumpavail) printf 'Package: jq\\n\\n';; policy) printf 'jq:\\n  Candidate: " + aptStubCandidate + "\\n';; esac\n",
	}
	for name, body := range scripts {
		writeExecutable(t, d+name, "#!/bin/sh\n"+body)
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
			if strings.HasPrefix(line, "apt-get ") && strings.HasSuffix(line, " update") {
				n++
			}
		}
		return n
	}
}

// updateAgainAtOnce lets each failed update be followed by another one.
func updateAgainAtOnce(t *testing.T) {
	t.Helper()
	again := aptUpdateAgain
	aptUpdateAgain = 0
	t.Cleanup(func() { aptUpdateAgain = again })
}

// The network is not there yet when the app starts. Once it is, a Debian package can be
// installed without another start.
func TestAptLists_AFailedUpdateIsTriedAgain(t *testing.T) {
	for _, how := range []string{"offline", "broken"} {
		t.Run(how, func(t *testing.T) {
			a, s, updates := newContainer(t, false)
			s.set(t, how)
			for range 2 { // two keys pressed in a search
				if err := a.ensureLists(t.Context()); err == nil {
					t.Error("ensureLists = nil although no list was fetched")
				}
			}
			if n := updates(); n != 1 {
				t.Errorf("%d updates within a minute of a failed one, want 1", n)
			}
			updateAgainAtOnce(t)
			s.clear(t, how)
			for range 2 {
				if err := a.ensureLists(t.Context()); err != nil {
					t.Errorf("ensureLists with the network back = %v", err)
				}
			}
			if n := updates(); n != 2 {
				t.Errorf("%d updates, want one more and none after it worked", n)
			}
		})
	}
}

// Only some of the sources could be reached. What is there is used at once, nobody waits
// for the next try, and what that brings is seen.
func TestAptLists_APartIsUsedAndCompletedLater(t *testing.T) {
	a, s, updates := newContainer(t, false)
	s.set(t, "part")
	if err := a.ensure(t.Context()); err != nil || !a.has("openssl") || a.has("jq") {
		t.Fatalf("ensure with a part of the lists = %v, openssl %v, jq %v, want the part", err, a.has("openssl"), a.has("jq"))
	}
	updateAgainAtOnce(t)
	s.clear(t, "part")
	if err := a.ensure(t.Context()); err != nil {
		t.Errorf("ensure while the rest is fetched = %v", err)
	}
	a.refreshing.Wait()
	if err := a.knownName(t.Context(), "jq"); err != nil {
		t.Errorf("knownName(jq) once the rest is there = %v", err)
	}
	if n := updates(); n != 2 {
		t.Errorf("%d updates, want 2", n)
	}
}

// A search that misses what the first update could not fetch brings it, also when another
// source fails still.
func TestAptLists_ASearchFetchesTheRest(t *testing.T) {
	a, s, updates := newContainer(t, false)
	s.set(t, "part")
	s.set(t, "third")
	if err := a.ensure(t.Context()); err != nil || a.stale() {
		t.Fatalf("ensure with a part of the lists = %v, stale %v within a minute", err, a.stale())
	}
	s.clear(t, "part")
	t.Run("due", func(t *testing.T) {
		updateAgainAtOnce(t)
		if !a.stale() {
			t.Error("stale = false although another update is due")
		}
		if err := a.ensureLists(t.Context()); err != nil {
			t.Errorf("ensureLists while the rest is fetched = %v", err)
		}
		a.wait()
	})
	if !a.stale() {
		t.Error("stale = false although an update came after the names were read")
	}
	a.refresh(t.Context())
	a.wait()
	if !a.has("jq") || a.stale() {
		t.Errorf("after the refresh jq %v, stale %v, want it known and nothing left to do", a.has("jq"), a.stale())
	}
	if n := updates(); n != 2 {
		t.Errorf("%d updates, want 2", n)
	}
}

// One source of the host is broken for good, so each update fails.
func TestListsFetch_WaitsLongerAfterEachFailure(t *testing.T) {
	done := make(chan struct{})
	close(done)
	for failed, minutes := range map[int]int{1: 1, 2: 2, 3: 4, 4: 8, 5: 15, 60: 15} {
		want := time.Duration(minutes) * time.Minute
		f := &listsFetch{done: done, err: errors.New("x"), failed: failed}
		f.ended = time.Now().Add(5*time.Second - want)
		early := f.over()
		f.ended = time.Now().Add(-want)
		if early || !f.over() {
			t.Errorf("after %d failures another update is due before %v (%v) or not then (%v)", failed, want, early, !f.over())
		}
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

func TestLatest_ADebianPackageWithoutAListSaysSo(t *testing.T) {
	for _, how := range []string{"offline", "broken"} {
		t.Run(how, func(t *testing.T) {
			a, s, _ := newContainer(t, false)
			var log lockedBuffer
			a.log = slog.New(slog.NewTextHandler(&log, nil))
			s.set(t, how)
			v := newTestVersionResolver(nil)
			v.aptIdx = a
			got, err := v.Latest(t.Context(), &Tool{Source: "apt:jq"}, nil)
			if !errors.Is(err, ErrUpstream) || !strings.Contains(err.Error(), "could not be fetched") {
				t.Errorf("Latest = %q, %v, want ErrUpstream that names the list", got, err)
			}
			a.refreshing.Wait()
			wantLogged(t, &log, "tools.apt_index.update_failed")
			wantLogged(t, &log, "reason.exit_status=100")
		})
	}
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
