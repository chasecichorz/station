package main

import (
	"reflect"
	"testing"
	"time"
)

func TestDecodeKeys(t *testing.T) {
	cases := map[string][]string{
		"\x1b[A":     {"up"},
		"\x1bOB":     {"down"},
		"\x1bOP":     {"f1"},
		"\x1b[15~":   {"f5"},
		"\x1b[24~":   {"f12"},
		"\x1b[1;2P":  {"f13"},
		"\x1b[15;2~": {"f17"},
		"\x1b[24;2~": {"f24"},
		"\x1b[[A":    {"f1"},
		"\x1b[3~":    {"delete"},
		"\x1b[1;5A":  nil,
		"\x1b":       {"esc"},
		"a S\r":      {"a", " ", "S", "enter"},
		"\x03":       nil,
	}
	for in, want := range cases {
		if got := decodeKeys([]byte(in)); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %v want %v", in, got, want)
		}
	}
}

func TestSchedule(t *testing.T) {
	text := "# comment\nhourly :30 cart F2\ndaily 08:00 load /a b/c.m3u8\nmon,fri 17:05 automation on\nnonsense\nhourly 3:00 cart f1\ndaily 25:00 cart f1\ndaily 08:00 cart f99\n"
	rules, errs := parseSchedule(text)
	if len(rules) != 3 || len(errs) != 4 {
		t.Fatalf("rules %d errs %v", len(rules), errs)
	}
	if rules[1].Arg != "/a b/c.m3u8" || rules[0].Arg != "f2" {
		t.Errorf("args %q %q", rules[1].Arg, rules[0].Arg)
	}
	// 2026-11-09 is a Monday.
	mon := time.Date(2026, 11, 9, 17, 5, 0, 0, time.Local)
	tue := mon.AddDate(0, 0, 1)
	if !rules[2].Matches(mon) || rules[2].Matches(tue) {
		t.Error("weekday matching")
	}
	if !rules[0].Matches(mon.Add(25*time.Minute)) || rules[0].Matches(mon) {
		t.Error("hourly matching")
	}
}

// constVoice is a voice holding a fixed number of frames at a fixed level.
func constVoice(bus Bus, level float32, frames int) *Voice {
	v := newVoice(bus, nil, 0)
	s := make([]float32, frames*Channels)
	for i := range s {
		s[i] = level
	}
	v.cur = s
	close(v.blocks)
	return v
}

func drain(m *Mixer) []Event {
	var out []Event
	for {
		select {
		case e := <-m.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func TestBusesStaySeparate(t *testing.T) {
	m := NewMixer()
	m.Add(constVoice(BusCue, 0.5, BlockFrames*3))
	m.render()
	if m.program[10] != 0 || m.monitor[10] != 0 {
		t.Error("cue audio reached the air")
	}
	if m.cue[10] != 0.5 {
		t.Errorf("cue level %v", m.cue[10])
	}
}

func TestMicReachesProgramOnlyAndDucks(t *testing.T) {
	m := NewMixer()
	m.Add(constVoice(BusAir, 0.4, BlockFrames*200))
	mic := &micInput{blocks: make(chan []float32, 8)}
	m.mu.Lock()
	m.mic = mic
	m.micTarget, m.airTarget = 1, m.Duck
	m.mu.Unlock()
	for range 20 {
		b := make([]float32, BlockSamples)
		for i := range b {
			b[i] = 0.3
		}
		mic.blocks <- b
		m.render()
	}
	if got := m.monitor[10]; got < 0.09 || got > 0.11 {
		t.Errorf("ducked monitor %v, want about 0.1 with no microphone", got)
	}
	if got := m.program[10]; got < 0.39 || got > 0.41 {
		t.Errorf("program %v, want about 0.4", got)
	}
}

func TestArmStartsNextOnceAtRightFrame(t *testing.T) {
	m := NewMixer()
	a, b := constVoice(BusAir, 0.1, BlockFrames*10), constVoice(BusAir, 0.2, BlockFrames*10)
	m.Add(a)
	if !m.Arm(a, b, BlockFrames*4, 0) {
		t.Fatal("arm failed")
	}
	for range 3 {
		m.render()
	}
	if m.CountBus(BusAir) != 1 {
		t.Fatal("next started early")
	}
	m.render()
	if m.CountBus(BusAir) != 2 {
		t.Fatal("next did not start at its frame")
	}
	m.render()
	if m.program[4] < 0.29 || m.program[4] > 0.31 {
		t.Errorf("overlap level %v", m.program[4])
	}
	for range 20 {
		m.render()
	}
	starts, ends := 0, 0
	for _, e := range drain(m) {
		if e.Kind == EvStarted {
			starts++
		} else {
			ends++
		}
	}
	if starts != 2 || ends != 2 {
		t.Errorf("starts %d ends %d", starts, ends)
	}
}

func TestArmFiresWhenTrackEndsEarly(t *testing.T) {
	m := NewMixer()
	a, b := constVoice(BusAir, 0.1, BlockFrames/2), constVoice(BusAir, 0.2, BlockFrames*10)
	m.Add(a)
	m.Arm(a, b, BlockFrames*1000, 0)
	m.render()
	m.render()
	if m.CountBus(BusAir) != 1 || m.program[4] < 0.19 {
		t.Errorf("next did not take over: %d %v", m.CountBus(BusAir), m.program[4])
	}
	if m.Arm(a, b, 0, 0) {
		t.Error("arming a finished voice should fail")
	}
}

func TestFadeEndsVoice(t *testing.T) {
	m := NewMixer()
	v := constVoice(BusAir, 0.5, Rate*10)
	m.Add(v)
	m.render()
	m.Fade(v, 0.05)
	for range 5 {
		m.render()
	}
	if m.CountBus(BusAir) != 0 {
		t.Error("voice survived its fade")
	}
}

func TestSoftClipBounds(t *testing.T) {
	if softClip(0.5) != 0.5 {
		t.Error("clipped a quiet sample")
	}
	for _, x := range []float32{1, 2, 50} {
		if y := softClip(x); y > 1 || y < 0.85 || softClip(-x) != -y {
			t.Errorf("softClip(%v)=%v", x, y)
		}
	}
}

func TestFmtDur(t *testing.T) {
	for in, want := range map[float64]string{1: "1 second", 42.2: "42 seconds", 222: "3:42", 3723: "1:02:03", -4: "0 seconds"} {
		if got := fmtDur(in); got != want {
			t.Errorf("%v: %q", in, got)
		}
	}
}

// feedTT puts one block of level on the TeamTalk input.
func feedTT(m *Mixer, level float32) {
	b := make([]float32, BlockSamples)
	for i := range b {
		b[i] = level
	}
	m.ttIn.blocks <- b
}

func TestTeamTalkNeverComesBack(t *testing.T) {
	m := NewMixer()
	m.ttIn = &micInput{blocks: make(chan []float32, 8)}
	m.SetTT(TTSettings{OnAir: true, Send: true, Duck: false, Monitor: true, Recv: 1, SendLevel: 1})
	m.Add(constVoice(BusAir, 0.2, BlockFrames*100))
	for range 20 {
		feedTT(m, 0.3)
		m.render()
	}
	if got := m.program[10]; got < 0.49 || got > 0.51 {
		t.Errorf("program %v, want music plus caller, about 0.5", got)
	}
	if got := m.monitor[10]; got < 0.49 || got > 0.51 {
		t.Errorf("monitor %v, want music plus caller", got)
	}
	if got := m.send[10]; got < 0.19 || got > 0.21 {
		t.Errorf("send %v, want music only, about 0.2", got)
	}
}

func TestSendCarriesMicButNotCallers(t *testing.T) {
	m := NewMixer()
	m.ttIn = &micInput{blocks: make(chan []float32, 8)}
	m.SetTT(TTSettings{OnAir: true, Send: true, Recv: 1, SendLevel: 1})
	mic := &micInput{blocks: make(chan []float32, 8)}
	m.mic, m.micTarget = mic, 1
	for range 20 {
		b := make([]float32, BlockSamples)
		for i := range b {
			b[i] = 0.25
		}
		mic.blocks <- b
		feedTT(m, 0.3)
		m.render()
	}
	if got := m.send[10]; got < 0.24 || got > 0.26 {
		t.Errorf("send %v, want the microphone only", got)
	}
}

func TestCallersDuckMusicAndSendOffIsSilent(t *testing.T) {
	m := NewMixer()
	m.ttIn = &micInput{blocks: make(chan []float32, 8)}
	m.SetTT(TTSettings{OnAir: true, Send: false, Duck: true, Monitor: false, Recv: 1, SendLevel: 1})
	m.Add(constVoice(BusAir, 0.4, BlockFrames*100))
	for range 20 {
		feedTT(m, 0.1)
		m.render()
	}
	if got := m.monitor[10]; got < 0.09 || got > 0.11 {
		t.Errorf("monitor %v, want ducked music with no caller", got)
	}
	if m.send[10] != 0 {
		t.Errorf("send should be silent, got %v", m.send[10])
	}
}

func TestShiftTabKey(t *testing.T) {
	if got := decodeKeys([]byte("\x1b[Z\t")); !reflect.DeepEqual(got, []string{"shifttab", "tab"}) {
		t.Errorf("got %v", got)
	}
}

func TestRouterIgnoresOurOwnStreams(t *testing.T) {
	own := ttStream{Properties: map[string]any{"application.name": "Station Callers", "application.process.binary": "pacat"}}
	real := ttStream{Properties: map[string]any{"application.process.binary": "teamtalk5"}}
	other := ttStream{Properties: map[string]any{"application.name": "Firefox"}}
	if own.isTeamTalk() || other.isTeamTalk() || !real.isTeamTalk() {
		t.Error("wrong streams matched")
	}
}

func TestSinkCountsDroppedAudio(t *testing.T) {
	s := &Sink{ch: make(chan []byte, 1)}
	m := NewMixer()
	m.sinks[s] = struct{}{}
	s.ch <- nil
	close(m.stop)
	m.mu.Lock()
	for s := range m.sinks {
		select {
		case s.ch <- []byte{}:
		default:
			s.Dropped.Add(1)
		}
	}
	m.mu.Unlock()
	if s.Dropped.Load() != 1 {
		t.Errorf("dropped %d", s.Dropped.Load())
	}
}
