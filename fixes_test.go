package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNextBackoff(t *testing.T) {
	var d time.Duration
	var got []time.Duration
	for range 6 {
		d = nextBackoff(d)
		got = append(got, d/time.Second)
	}
	if want := []time.Duration{5, 10, 20, 40, 60, 60}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

func TestRetrierTellsOncePerOutage(t *testing.T) {
	var r retrier
	now := time.Unix(1000, 0)
	if !r.due(now) || !r.tried(now) {
		t.Fatal("the first attempt should be due and should be announced")
	}
	if r.due(now.Add(4 * time.Second)) {
		t.Error("due again before 5 seconds")
	}
	if !r.due(now.Add(5*time.Second)) || r.tried(now.Add(5*time.Second)) {
		t.Error("the second attempt should be due, and not announced again")
	}
	if r.healthy(now.Add(6 * time.Second)) {
		t.Error("called restored a second after an attempt")
	}
	if !r.healthy(now.Add(14 * time.Second)) {
		t.Error("not called restored after staying up")
	}
	if r.healthy(now.Add(15*time.Second)) || r.down {
		t.Error("restored said twice")
	}
}

func TestProgressWatch(t *testing.T) {
	n := 0
	p := &progressWatch{started: func() { n++ }}
	for _, chunk := range []string{"bitrate=N/A\ntotal_", "size=N/A\nout_time_us=0\nprogress=continue\n", "total_si", "ze=4096\nout_time_us=900\n"} {
		before := n
		p.Write([]byte(chunk))
		if strings.Contains(chunk, "4096") != (n > before) {
			t.Errorf("after %q started was called %d times", chunk, n)
		}
	}
	p.Write([]byte("total_size=8192\n"))
	if n != 1 {
		t.Errorf("started called %d times, want once", n)
	}
	for line, want := range map[string]bool{"total_size=1": true, "out_time_us=5": true, "total_size=0": false,
		"total_size=N/A": false, "speed=2.0x": false, "progress=continue": false, "": false} {
		if progressShowsOutput(line) != want {
			t.Errorf("%q: want %v", line, want)
		}
	}
}

func TestClassifyFailure(t *testing.T) {
	cases := map[string]failure{
		"[http @ 0x1] HTTP error 401 Unauthorized":                                failRefused,
		"Server returned 403 Forbidden (access denied)":                           failRefused,
		"Server returned 401 Unauthorized (authorization failed)":                 failRefused,
		"Error writing trailer: No space left on device":                          failDiskFull,
		"Connection to tcp://example.org:8401 failed: Connection refused":         failOther,
		"Error opening output http://h:4030/live: Connection timed out":           failOther,
		"Server returned 404 Not Found":                                           failOther,
		"the encoder stopped":                                                     failOther,
		"Error opening output /music/403 forbidden songs/x.flac: Input/output er": failRefused, // Odd, but harmless.
	}
	for msg, want := range cases {
		if got := classifyFailure(msg); got != want {
			t.Errorf("%q: got %v want %v", msg, got, want)
		}
	}
}

// fakeFfmpeg puts a script called ffmpeg first on the path. No real encoder,
// server or sound device is involved.
func fakeFfmpeg(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/bin:/usr/bin:/run/current-system/sw/bin")
	return dir
}

type notes struct {
	mu   sync.Mutex
	list []string
}

func (n *notes) add(s string) { n.mu.Lock(); n.list = append(n.list, s); n.mu.Unlock() }
func (n *notes) all() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.list...)
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 400 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestEncoderSaysRunningOnlyOnceOutputIsWritten(t *testing.T) {
	dir := fakeFfmpeg(t, `read line < "$GO" ; echo total_size=2048; cat > /dev/null`)
	gate := filepath.Join(dir, "go")
	if err := exec.Command("mkfifo", gate).Run(); err != nil {
		t.Skip("no mkfifo here")
	}
	t.Setenv("GO", gate)
	var n notes
	e := StartEncoder(NewMixer(), &Encoder{Name: "Stream", Retry: true, Notify: n.add,
		ArgsFn: func() []string { return nil }})
	time.Sleep(300 * time.Millisecond)
	if e.Running() || len(n.all()) != 0 {
		t.Fatalf("called running before any output: %v", n.all())
	}
	os.WriteFile(gate, []byte("go\n"), 0o600) // The pretend server answers.
	waitFor(t, "the running message", func() bool { return e.Running() })
	if got := n.all(); !reflect.DeepEqual(got, []string{"Stream running."}) {
		t.Errorf("messages %v", got)
	}
	e.Stop()
	if e.Running() {
		t.Error("still running after stop")
	}
}

func TestEncoderRefusedTriesOtherWayOnceThenStops(t *testing.T) {
	// A wrong password: the first attempt falls back to the other way of
	// sending the login, the second is refused too, and it stops.
	fakeFfmpeg(t, `echo "Server returned 401 Unauthorized (authorization failed)" >&2; exit 1`)
	var n notes
	var mu sync.Mutex
	attempts, asked, gaveUp := 0, 0, 0
	e := StartEncoder(NewMixer(), &Encoder{Name: "Stream", Retry: true, Notify: n.add,
		ArgsFn:   func() []string { mu.Lock(); attempts++; mu.Unlock(); return nil },
		Fallback: func() bool { mu.Lock(); defer mu.Unlock(); asked++; return asked == 1 },
		GaveUp:   func() { mu.Lock(); gaveUp++; mu.Unlock() }})
	select {
	case <-e.finished:
	case <-time.After(4 * time.Second):
		t.Fatal("the encoder kept retrying a refused login")
	}
	if attempts != 2 || gaveUp != 1 {
		t.Errorf("attempts %d, gave up %d", attempts, gaveUp)
	}
	got := n.all()
	if len(got) != 1 || !strings.Contains(got[0], "refused the username or password") {
		t.Errorf("messages %v", got)
	}
}

func TestRecorderStopsOnFullDiskAndLeavesNoEmptyFile(t *testing.T) {
	fakeFfmpeg(t, `for a; do last=$a; done; : > "$last"; echo "av_interleaved_write_frame(): No space left on device" >&2; exit 1`)
	out := filepath.Join(t.TempDir(), "show.flac")
	var n notes
	attempts := 0
	e := StartEncoder(NewMixer(), &Encoder{Name: "FLAC recording", Retry: true, File: true, Notify: n.add,
		ArgsFn: func() []string { attempts++; return []string{"-x", out} }})
	select {
	case <-e.finished:
	case <-time.After(4 * time.Second):
		t.Fatal("the recorder kept retrying on a full disk")
	}
	if attempts != 1 {
		t.Errorf("%d attempts, want 1", attempts)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("the empty file was left behind")
	}
	if got := n.all(); len(got) != 1 || !strings.Contains(got[0], "disk is full") {
		t.Errorf("messages %v", got)
	}
}

func TestMicWatch(t *testing.T) {
	now := time.Unix(5000, 0)
	if micWatch(false, time.Time{}, now) != micFine {
		t.Error("a working microphone")
	}
	if micWatch(true, time.Time{}, now) != micReopen {
		t.Error("first failure should reopen")
	}
	if micWatch(true, now.Add(-2*time.Second), now) != micGiveUp {
		t.Error("failing again straight after a reopen should give up")
	}
	if micWatch(true, now.Add(-time.Minute), now) != micReopen {
		t.Error("a failure long after a reopen is a new one")
	}
}

func TestDeadMicIsNoticedAndDropped(t *testing.T) {
	m := NewMixer()
	mic := &micInput{blocks: make(chan []float32, 8)}
	m.mu.Lock()
	m.mic, m.micTarget = mic, 1
	m.mu.Unlock()
	if m.MicDead() {
		t.Fatal("dead before it died")
	}
	mic.dead.Store(true)
	close(mic.blocks)
	if !m.MicDead() {
		t.Fatal("a stopped microphone was not noticed")
	}
	m.DropMic()
	m.Add(constVoice(BusAir, 0.4, BlockFrames*200))
	for range 20 {
		m.render()
	}
	if got := m.program[10]; got < 0.39 || got > 0.41 {
		t.Errorf("music at %v after the microphone was dropped, want it back at 0.4", got)
	}
	if m.MicDead() {
		t.Error("still counted as dead after being dropped")
	}
}

func TestArmable(t *testing.T) {
	if armable(0) || armable(-1) || !armable(180) {
		t.Error("only a known length can time the next track")
	}
}

func chicago(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skip("no time zone data here")
	}
	return loc
}

func rule(t *testing.T, line string) *Rule {
	t.Helper()
	r, err := parseRule(line)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestScheduleFiresOncePerDueTime(t *testing.T) {
	loc := chicago(t)
	r := rule(t, "daily 08:00 cart f1")
	rules := []*Rule{r}
	at := func(h, m, s int) time.Time { return time.Date(2026, 6, 10, h, m, s, 0, loc) }
	if run, _ := dueRules(rules, at(7, 59, 0), at(7, 59, 59)); len(run) != 0 {
		t.Error("ran early")
	}
	if run, _ := dueRules(rules, at(7, 59, 59), at(8, 0, 0)); len(run) != 1 {
		t.Error("did not run on time")
	}
	if run, _ := dueRules(rules, at(8, 0, 0), at(8, 0, 30)); len(run) != 0 {
		t.Error("ran twice in its minute")
	}
	// The clock is put back 40 seconds, and passes 08:00 again.
	if run, _ := dueRules(rules, at(7, 59, 50), at(8, 0, 10)); len(run) != 0 {
		t.Error("ran again after the clock went back")
	}
	// The program was busy from 07:59 to 08:03 the next day: still runs.
	next := func(h, m int) time.Time { return time.Date(2026, 6, 11, h, m, 0, 0, loc) }
	if run, missed := dueRules(rules, next(7, 59), next(8, 3)); len(run) != 1 || missed != 0 {
		t.Errorf("a few minutes late: run %d missed %d", len(run), missed)
	}
	// Asleep for hours: reported as missed, not run long after its time.
	later := func(h int) time.Time { return time.Date(2026, 6, 12, h, 0, 0, 0, loc) }
	if run, missed := dueRules(rules, later(6), later(11)); len(run) != 0 || missed != 1 {
		t.Errorf("hours late: run %d missed %d", len(run), missed)
	}
	if run, missed := dueRules(rules, later(11), later(12)); len(run) != 0 || missed != 0 {
		t.Error("a missed event was counted twice")
	}
}

func TestScheduleAcrossClockChanges(t *testing.T) {
	loc := chicago(t)
	// 8 March 2026: 02:00 becomes 03:00, so 02:30 never shows on the clock.
	spring := rule(t, "daily 02:30 cart f1")
	fired := 0
	last := time.Date(2026, 3, 8, 0, 0, 0, 0, loc)
	for now := last; now.Before(time.Date(2026, 3, 8, 6, 0, 0, 0, loc)); now = now.Add(time.Minute) {
		run, missed := dueRules([]*Rule{spring}, last, now)
		fired += len(run) + missed
		last = now
	}
	if fired != 1 {
		t.Errorf("the 02:30 rule ran %d times on the night clocks go forward, want 1", fired)
	}
	// 1 November 2026: 02:00 becomes 01:00, so 01:30 happens twice.
	autumn := rule(t, "daily 01:30 cart f1")
	hourly := rule(t, "hourly :30 cart f2")
	fired, hours := 0, 0
	last = time.Date(2026, 11, 1, 0, 0, 0, 0, loc)
	for now := last; now.Before(time.Date(2026, 11, 1, 5, 0, 0, 0, loc)); now = now.Add(time.Minute) {
		run, _ := dueRules([]*Rule{autumn}, last, now)
		fired += len(run)
		run, _ = dueRules([]*Rule{hourly}, last, now)
		hours += len(run)
		last = now
	}
	if fired != 1 {
		t.Errorf("the 01:30 rule ran %d times on the night clocks go back, want 1", fired)
	}
	if hours != 6 {
		t.Errorf("the hourly rule ran %d times in those six real hours, want 6", hours)
	}
	// A weekday rule keeps its day. 2026-11-09 is a Monday.
	mon := rule(t, "mon 17:05 automation on")
	if _, ok := mon.LastDue(time.Date(2026, 11, 9, 17, 4, 0, 0, loc), time.Date(2026, 11, 9, 17, 5, 0, 0, loc)); !ok {
		t.Error("Monday rule not due on Monday")
	}
	if _, ok := mon.LastDue(time.Date(2026, 11, 10, 17, 4, 0, 0, loc), time.Date(2026, 11, 10, 17, 5, 0, 0, loc)); ok {
		t.Error("Monday rule due on Tuesday")
	}
}

func TestRestoreKeepsTracksWhoseDriveIsAway(t *testing.T) {
	paths := []string{"/music/a.mp3", "/drive/b.mp3", "/music/c.mp3"}
	a, c := &Track{Path: paths[0], Duration: 10}, &Track{Path: paths[2], Duration: 30}
	items, next, missing := restoredItems(paths, []*Track{a, nil, c}, 1)
	if len(items) != 3 || missing != 1 {
		t.Fatalf("items %d missing %d", len(items), missing)
	}
	if items[1].Track.Path != paths[1] || next != items[1] {
		t.Error("the track that could not be read lost its place")
	}
	if items[1].Track.Name() != "b" {
		t.Errorf("name %q", items[1].Track.Name())
	}
}

func TestScanKeepsLibraryWhenFolderIsEmptyOrGone(t *testing.T) {
	home := t.TempDir()
	here, emptyMount, gone := filepath.Join(home, "here"), filepath.Join(home, "mount"), filepath.Join(home, "gone")
	os.MkdirAll(here, 0o755)
	os.MkdirAll(emptyMount, 0o755)
	l := OpenLibrary(home)
	for _, p := range []string{filepath.Join(emptyMount, "x.mp3"), filepath.Join(gone, "sub", "y.flac"), filepath.Join(here, "old.mp3")} {
		l.tracks[p] = &Track{Path: p, Duration: 60}
	}
	// "here" has something in it that is not music, so it counts as empty of
	// music too and keeps what was known.
	found, failed, absent := l.Scan([]string{here, emptyMount, gone})
	if found != 3 || failed != 0 || len(absent) != 3 {
		t.Fatalf("found %d failed %d absent %v", found, failed, absent)
	}
	if l.Get(filepath.Join(gone, "sub", "y.flac")) == nil {
		t.Error("tracks on a missing drive were forgotten")
	}
	if !under("/a/b/c.mp3", "/a/b") || under("/a/bc/d.mp3", "/a/b") || under("/a/x.mp3", "/a/b") {
		t.Error("under")
	}
}

func TestResolveKeepsRememberedTrackWhenFileIsAway(t *testing.T) {
	l := OpenLibrary(t.TempDir())
	p := "/nowhere/drive/song.mp3"
	l.tracks[p] = &Track{Path: p, Duration: 200}
	got := l.ResolveEach([]string{p, "/nowhere/else.mp3"})
	if got[0] == nil || got[0].Duration != 200 || got[1] != nil {
		t.Errorf("got %v", got)
	}
}

func TestWriteAtomicModeIsPrivateAndReplaces(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.ini")
	os.WriteFile(p+".tmp", []byte("left over"), 0o644)
	for _, text := range []string{"one", "two"} {
		if err := writeAtomicMode(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(p)
		st, _ := os.Stat(p)
		if string(b) != text || st.Mode().Perm() != 0o600 {
			t.Errorf("content %q mode %v", b, st.Mode().Perm())
		}
	}
	if _, err := os.Stat(p + ".tmp"); err == nil {
		t.Error("temporary file left behind")
	}
}

func TestConfigSavesAndLoads(t *testing.T) {
	dir := t.TempDir()
	c, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	c.Set("stream_password", "s3cret")
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	c2, err := LoadConfig(dir)
	if err != nil || c2.Str("stream_password") != "s3cret" || c2.Bool("stream_https") {
		t.Errorf("reloaded: %v %q", err, c2.Str("stream_password"))
	}
	if st, _ := os.Stat(filepath.Join(dir, "config.ini")); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode().Perm())
	}
}

func TestStreamLoginStaysOffTheCommandLine(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := LoadConfig(dir)
	cfg.Set("stream_user", "dj")
	cfg.Set("stream_password", "hunter2")
	cfg.Set("stream_name", "My\r\nX-Bad: 1")
	a := &App{dir: dir, cfg: cfg}
	if err := a.writeStreamHeaders(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(a.streamHeadersPath())
	want := "Authorization: Basic ZGo6aHVudGVyMg==\r\nIce-Name: My  X-Bad: 1\r\nIce-Public: 0\r\n"
	if string(b) != want {
		t.Errorf("headers %q", b)
	}
	if st, _ := os.Stat(a.streamHeadersPath()); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode().Perm())
	}
	if u := a.streamURL(false); strings.Contains(u, "hunter2") || strings.Contains(u, "dj") || u != "http://localhost:8000/stream" {
		t.Errorf("url %q", u)
	}
	if u := a.streamURL(true); u != "http://dj:hunter2@localhost:8000/stream" {
		t.Errorf("fallback url %q", u)
	}
	cfg.Set("stream_https", "true")
	if u := a.streamURL(false); !strings.HasPrefix(u, "https://") {
		t.Errorf("https url %q", u)
	}
}

func TestIncompleteEscape(t *testing.T) {
	for in, want := range map[string]bool{
		"\x1b": true, "\x1b[": true, "\x1b[1": true, "\x1b[1;2": true, "\x1bO": true, "\x1b[[": true, "a\x1b": true,
		"\x1b[A": false, "\x1b[15~": false, "\x1bOP": false, "\x1b[[A": false, "abc": false, "": false, "\x1b[A\x1b[B": false,
		"\x1bx": false,
	} {
		if got := incompleteEscape([]byte(in)); got != want {
			t.Errorf("%q: got %v want %v", in, got, want)
		}
	}
}

func TestEmptyReadOnlyQuitsWhenTerminalIsGone(t *testing.T) {
	cfg, _ := LoadConfig(t.TempDir())
	a := &App{cfg: cfg}
	a.onInput([]byte{})
	if a.quit {
		t.Error("a stray Ctrl+D quit the program")
	}
	a.onInput(nil)
	if !a.quit {
		t.Error("a closed terminal did not quit")
	}
}

func TestStalledAirOutputDoesNotStopTheProgramme(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close() // Nobody ever reads: a sound device that has hung.
	m := NewMixer()
	m.airOut.Store(&pipeOut{cmd: &exec.Cmd{}, w: w})
	s := m.AddSink()
	go m.Run()
	got := 0
	deadline := time.After(2500 * time.Millisecond)
loop:
	for {
		select {
		case <-s.ch:
			got++
		case <-deadline:
			break loop
		}
	}
	// 2.5 seconds is about 117 blocks. The pipe takes the first few, then
	// the loop waits half a second once and carries on by the clock.
	if got < 70 {
		t.Errorf("the programme got only %d blocks while the air output was stuck", got)
	}
	finished := make(chan struct{})
	go func() { m.Shutdown(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown hung on the stuck air output")
	}
	select {
	case n := <-m.Notice:
		if !strings.Contains(n, "stopped taking sound") {
			t.Errorf("notice %q", n)
		}
	default:
		t.Error("the operator was not told")
	}
}
