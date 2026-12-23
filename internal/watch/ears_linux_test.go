package watch

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func setLimits(t *testing.T, folders, instances int) {
	old := limits
	limits = func() (int, int) { return folders, instances }
	t.Cleanup(func() { limits = old })
}

// ourFolders is how many this process listens to.
func ourFolders() int { return inUse().all }

func TestLeavesTheUsersLimitAlone(t *testing.T) {
	b := newBox(t)
	for i := range 100 {
		b.write(fmt.Sprintf("many/%d/f", i), "")
	}
	before := ourFolders()
	setLimits(t, 4*(before+60)+before, 128)
	a := watchBox(t, b.dir)
	if l := a.expect("ready"); l.Hears != "some" || l.Why != "limit" {
		t.Fatalf("%+v", l)
	}
	if n := ourFolders() - before; n > 40 {
		t.Errorf("%d folders are listened to after the limit was met", n)
	}
	a.settle()
	b.git("tag", "still-heard")
	a.expect("changed")
	a.end()
	<-a.code
	if n := ourFolders() - before; n > 0 {
		t.Errorf("%d folders are left", n)
	}

	// Grown over the limit while it listens.
	b.must(os.RemoveAll(b.path("many")))
	a = watchBox(t, b.dir)
	if l := a.expect("ready"); l.Hears != "all" {
		t.Fatalf("%+v", l)
	}
	for i := range 100 {
		b.write(fmt.Sprintf("many/%d/f", i), "")
	}
	for {
		l, ok := a.next(10 * time.Second)
		if !ok {
			t.Fatal("it does not say that it hears less now")
		}
		if l.Type == "ready" {
			if l.Hears != "some" || l.Why != "limit" {
				t.Errorf("%+v", l)
			}
			break
		}
		a.looks()
	}

	// No instance is taken where the user is short of them: the first watch has one.
	setLimits(t, 100_000, 1)
	if l := watchBox(t, b.dir).expect("end"); l.Why != "limit" {
		t.Errorf("%+v", l)
	}
}

func TestSharesTheLimitWithItsOwnKind(t *testing.T) {
	folders := 40_000
	setLimits(t, folders, 128)
	for _, c := range []struct {
		u    use
		room int
	}{
		{use{}, 10_000},
		{use{ours: 4_000, all: 4_000}, 6_000},
		{use{ours: 9_990, all: 20_000}, 10},
		{use{ours: 10_500, all: 20_000}, 0},
		{use{all: 38_000}, 1_000}, // the editor has nearly all of them
		{use{instances: 100}, 0},
	} {
		if got := c.u.room(); got != c.room {
			t.Errorf("%+v leaves %d, not %d", c.u, got, c.room)
		}
	}
	if allowed(1_000_000) != maxFolders {
		t.Error("the share has no upper end")
	}

	// Another process is counted by what it has open: this test's own child here.
	d := t.TempDir()
	comm, _ := os.ReadFile("/proc/self/comm")
	old := ownName
	ownName = strings.TrimSpace(string(comm))
	defer func() { ownName = old }()
	e, err := newEars()
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	if err := e.add(d); err != nil {
		t.Fatal(err)
	}
	c := exec.Command(os.Args[0], "-test.run=TestHelperListens")
	c.Env = append(os.Environ(), "WATCH_HELPER="+d, "WATCH_HELPER_NAME="+ownName)
	out, err := c.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Process.Kill(); _ = c.Wait() }()
	var before int
	if _, err := fmt.Fscanf(out, "ready %d\n", &before); err != nil {
		t.Fatal(err)
	}
	if u := inUse(); u.ours != 1 || u.before != 0 {
		t.Errorf("counts %d folders of another run, not 1, and %d of an earlier one, not 0", u.ours, u.before)
	}
	// Two that began together do not both step back.
	if before != 1 {
		t.Errorf("the later one counts %d folders of the earlier one, not 1", before)
	}
	setLimits(t, 4, 128)
	if allowed(4) != 1 || e.crowded() {
		t.Error("the earlier one steps back for the later one")
	}
}

func TestHelperListens(t *testing.T) {
	d := os.Getenv("WATCH_HELPER")
	if d == "" {
		t.Skip("for TestSharesTheLimitWithItsOwnKind")
	}
	ownName = os.Getenv("WATCH_HELPER_NAME")
	e, err := newEars()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.add(d); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("ready %d\n", inUse().before)
	time.Sleep(time.Minute)
}

func TestTrustsKnownFileSystemsOnly(t *testing.T) {
	if trusted("/proc") {
		t.Error("/proc is trusted")
	}
}
