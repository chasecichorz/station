package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// All audio inside the program is 48 kHz stereo, processed in small blocks.
const (
	Rate         = 48000
	Channels     = 2
	BlockFrames  = 1024
	BlockSamples = BlockFrames * Channels
	BlockBytes   = BlockSamples * 2
)

// Bus says where a voice is heard. Air goes to listeners, cue only to the
// operator.
type Bus int

const (
	BusAir Bus = iota
	BusCue
)

type EventKind int

const (
	EvStarted EventKind = iota
	EvEnded
)

type Event struct {
	Kind  EventKind
	Voice *Voice
}

// Voice is one playing sound: a decoded file or a generated tone.
type Voice struct {
	Bus    Bus
	Tag    any
	Offset float64

	blocks    chan []float32
	quit      chan struct{}
	closeOnce sync.Once
	cmd       *exec.Cmd

	played atomic.Int64
	paused atomic.Bool

	// Everything below belongs to the mixer and is guarded by its lock.
	cur        []float32
	gain       float32
	target     float32
	step       float32
	stopAtZero bool
	armed      *Voice
	armAt      int64
	armFade    float64
	started    bool
}

func childAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}

// NewFileVoice starts decoding a file from offset seconds. It begins filling
// its buffer straight away but makes no sound until added to the mixer.
func NewFileVoice(path string, offset float64, bus Bus, tag any) (*Voice, error) {
	args := []string{"-nostdin", "-v", "error"}
	if offset > 0 {
		args = append(args, "-ss", strconv.FormatFloat(offset, 'f', 3, 64))
	}
	args = append(args, "-i", path, "-vn", "-f", "s16le",
		"-ac", strconv.Itoa(Channels), "-ar", strconv.Itoa(Rate), "pipe:1")
	cmd := exec.Command("ffmpeg", args...)
	cmd.SysProcAttr = childAttr()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	v := newVoice(bus, tag, offset)
	v.cmd = cmd
	go func() {
		v.decode(out)
		cmd.Wait()
	}()
	return v, nil
}

func newVoice(bus Bus, tag any, offset float64) *Voice {
	return &Voice{Bus: bus, Tag: tag, Offset: offset, gain: 1, target: 1,
		blocks: make(chan []float32, 64), quit: make(chan struct{})}
}

// NewToneVoice makes a short sine beep, used for alarms on the cue bus.
func NewToneVoice(freq float64, ms int) *Voice {
	v := newVoice(BusCue, nil, 0)
	frames := Rate * ms / 1000
	s := make([]float32, frames*Channels)
	edge := Rate / 200
	for i := 0; i < frames; i++ {
		g := 0.25
		if i < edge {
			g *= float64(i) / float64(edge)
		} else if frames-i < edge {
			g *= float64(frames-i) / float64(edge)
		}
		x := float32(g * math.Sin(2*math.Pi*freq*float64(i)/Rate))
		s[i*2], s[i*2+1] = x, x
	}
	v.blocks <- s
	close(v.blocks)
	return v
}

func (v *Voice) decode(r io.Reader) {
	defer close(v.blocks)
	buf := make([]byte, BlockBytes)
	for {
		n, err := io.ReadFull(r, buf)
		samples := n / 2
		samples -= samples % Channels
		if samples > 0 {
			b := make([]float32, samples)
			for i := range b {
				b[i] = float32(int16(binary.LittleEndian.Uint16(buf[i*2:]))) / 32768
			}
			select {
			case v.blocks <- b:
			case <-v.quit:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (v *Voice) pull(dst []float32) (n int, done bool) {
	for n < len(dst) {
		if len(v.cur) == 0 {
			select {
			case b, ok := <-v.blocks:
				if !ok {
					return n, true
				}
				v.cur = b
			default:
				return n, false
			}
		}
		c := copy(dst[n:], v.cur)
		v.cur = v.cur[c:]
		n += c
	}
	return n, false
}

// Position is the current place in the file, in seconds.
func (v *Voice) Position() float64 {
	return v.Offset + float64(v.played.Load())/Rate
}

// Close stops the decoder. It is safe to call more than once.
func (v *Voice) Close() {
	v.closeOnce.Do(func() {
		close(v.quit)
		if v.cmd != nil && v.cmd.Process != nil {
			v.cmd.Process.Kill()
		}
	})
}

func (v *Voice) fade(secs float64) {
	v.target = 0
	v.stopAtZero = true
	if secs <= 0 {
		v.gain = 0
		v.step = 0
		return
	}
	v.step = -v.gain / float32(secs*Rate)
}

// fixedLevel marks the TeamTalk paths, which must always run at full level.
// PipeWire remembers volumes per application, so a level saved earlier must
// not be able to silence them. Each stream also has its own client name for
// the same reason.
func fixedLevel(stream string) bool { return stream == "Send" || stream == "Callers" }

// pipeOut is a running pacat process that plays what we write to it.
type pipeOut struct {
	cmd *exec.Cmd
	w   *os.File
}

func openOut(device, stream string, latencyMs int) (*pipeOut, error) {
	if device == "none" {
		return nil, nil
	}
	args := []string{"--playback", "--raw", "--format=s16le",
		"--rate=" + strconv.Itoa(Rate), "--channels=" + strconv.Itoa(Channels),
		"--latency-msec=" + strconv.Itoa(latencyMs),
		"--client-name=Station " + stream, "--stream-name=" + stream}
	if fixedLevel(stream) {
		args = append(args, "--volume=65536", "--property=state.restore-props=false")
	}
	if device != "" && device != "default" {
		args = append(args, "--device="+device)
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("pacat", args...)
	cmd.Stdin = r
	cmd.SysProcAttr = childAttr()
	if err := cmd.Start(); err != nil {
		r.Close()
		w.Close()
		return nil, err
	}
	r.Close()
	// Keep the pipe small so pressing a key is heard quickly.
	const fSetPipeSize = 1031
	syscall.Syscall(syscall.SYS_FCNTL, w.Fd(), fSetPipeSize, BlockBytes*2)
	go cmd.Wait()
	return &pipeOut{cmd: cmd, w: w}, nil
}

func (p *pipeOut) Close() {
	p.w.Close()
	if p.cmd.Process != nil {
		p.cmd.Process.Kill()
	}
}

// micInput captures the microphone, keeping latency low by discarding any
// backlog.
type micInput struct {
	cmd    *exec.Cmd
	blocks chan []float32
	primed bool
	dead   atomic.Bool
}

func openMic(device, stream string) (*micInput, error) {
	if device == "none" {
		return &micInput{blocks: make(chan []float32, 8)}, nil
	}
	args := []string{"--record", "--raw", "--format=s16le",
		"--rate=" + strconv.Itoa(Rate), "--channels=" + strconv.Itoa(Channels),
		"--latency-msec=30", "--client-name=Station " + stream, "--stream-name=" + stream}
	if fixedLevel(stream) {
		args = append(args, "--volume=65536", "--property=state.restore-props=false")
	}
	if device != "" && device != "default" {
		args = append(args, "--device="+device)
	}
	cmd := exec.Command("pacat", args...)
	cmd.SysProcAttr = childAttr()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	m := &micInput{cmd: cmd, blocks: make(chan []float32, 8)}
	go func() {
		buf := make([]byte, BlockBytes)
		for {
			if _, err := io.ReadFull(out, buf); err != nil {
				m.dead.Store(true)
				close(m.blocks)
				cmd.Wait()
				return
			}
			b := make([]float32, BlockSamples)
			for i := range b {
				b[i] = float32(int16(binary.LittleEndian.Uint16(buf[i*2:]))) / 32768
			}
			select {
			case m.blocks <- b:
			default:
			}
		}
	}()
	return m, nil
}

// take returns the next block. It waits for a small cushion first, so uneven
// arrival does not cause clicks, and discards any backlog to keep delay low.
func (m *micInput) take() []float32 {
	if !m.primed {
		if len(m.blocks) < 2 {
			return nil
		}
		m.primed = true
	}
	for {
		select {
		case b, ok := <-m.blocks:
			if !ok {
				return nil
			}
			if len(m.blocks) > 4 {
				continue
			}
			return b
		default:
			m.primed = false
			return nil
		}
	}
}

func (m *micInput) Close() {
	if m.cmd != nil && m.cmd.Process != nil {
		m.cmd.Process.Kill()
	}
}

// Sink receives the finished programme, for streaming or recording.
type Sink struct {
	ch      chan []byte
	Dropped atomic.Int64
}

// Mixer combines all voices, the microphone and TeamTalk into four outputs:
// monitor for the local speakers, program for listeners, cue for the operator,
// and send for TeamTalk. The send mix has no TeamTalk audio in it, which is
// what stops callers hearing themselves come back.
type Mixer struct {
	mu     sync.Mutex
	voices []*Voice
	Events chan Event
	Notice chan string
	sinks  map[*Sink]struct{}
	mic    *micInput
	airOut atomic.Pointer[pipeOut]
	cueOut atomic.Pointer[pipeOut]
	cueCh  chan []byte
	airCh  chan []byte
	// airStalled is set while the air output is not taking sound. Only the
	// audio loop touches it.
	airStalled bool
	ttIn       *micInput
	ttOut      atomic.Pointer[pipeOut]
	ttCh       chan []byte
	stop       chan struct{}
	stopped    chan struct{}

	micGain, micTarget float32
	airGain, airTarget float32
	Duck               float32
	MonitorMic         bool

	ttGain, ttGainTarget     float32
	sendGain, sendGainTarget float32
	ttDuck, ttMonitor        bool
	ttHold                   int

	air, cue, tmp, monitor, program, send []float32
}

func NewMixer() *Mixer {
	return &Mixer{
		Events: make(chan Event, 256), Notice: make(chan string, 16),
		sinks: map[*Sink]struct{}{}, cueCh: make(chan []byte, 16), ttCh: make(chan []byte, 16),
		airCh: make(chan []byte, 1),
		stop:  make(chan struct{}), stopped: make(chan struct{}),
		airGain: 1, airTarget: 1, Duck: 0.25,
		air: make([]float32, BlockSamples), cue: make([]float32, BlockSamples),
		tmp: make([]float32, BlockSamples), monitor: make([]float32, BlockSamples),
		program: make([]float32, BlockSamples), send: make([]float32, BlockSamples),
		ttMonitor: true,
	}
}

func (m *Mixer) emit(e Event) {
	select {
	case m.Events <- e:
	default:
	}
}

func (m *Mixer) notice(s string) {
	select {
	case m.Notice <- s:
	default:
	}
}

func approach(cur, target, step float32) float32 {
	if cur < target {
		cur += step
		if cur > target {
			cur = target
		}
	} else if cur > target {
		cur -= step
		if cur < target {
			cur = target
		}
	}
	return cur
}

func softClip(x float32) float32 {
	const t = 0.85
	if x > t {
		d := (x - t) / (1 - t)
		return t + (1-t)*d/(1+d)
	}
	if x < -t {
		d := (-x - t) / (1 - t)
		return -(t + (1-t)*d/(1+d))
	}
	return x
}

// render produces one block into monitor, program and cue.
func (m *Mixer) render() {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.air)
	clear(m.cue)
	kept := m.voices[:0]
	var activate []*Voice
	for _, v := range m.voices {
		if !v.started {
			v.started = true
			m.emit(Event{EvStarted, v})
		}
		if v.paused.Load() {
			kept = append(kept, v)
			continue
		}
		n, done := v.pull(m.tmp)
		bus := m.air
		if v.Bus == BusCue {
			bus = m.cue
		}
		for i := 0; i+1 < n; i += 2 {
			bus[i] += m.tmp[i] * v.gain
			bus[i+1] += m.tmp[i+1] * v.gain
			if v.gain != v.target {
				v.gain += v.step
				if (v.step < 0 && v.gain <= v.target) || (v.step > 0 && v.gain >= v.target) {
					v.gain = v.target
				}
			}
		}
		played := v.played.Add(int64(n / 2))
		if v.stopAtZero && v.gain == 0 {
			done = true
		}
		if v.armed != nil && (played >= v.armAt || done) {
			activate = append(activate, v.armed)
			v.armed = nil
			if v.armFade > 0 && !done {
				v.fade(v.armFade)
			}
		}
		if done {
			v.Close()
			m.emit(Event{EvEnded, v})
			continue
		}
		kept = append(kept, v)
	}
	for i := len(kept); i < len(m.voices); i++ {
		m.voices[i] = nil
	}
	m.voices = append(kept, activate...)

	var micBlock []float32
	if m.mic != nil {
		micBlock = m.mic.take()
	}
	var ttBlock []float32
	if m.ttIn != nil {
		ttBlock = m.ttIn.take()
	}
	if ttBlock != nil && m.ttDuck && m.ttGainTarget > 0 {
		for _, x := range ttBlock {
			if x > 0.02 || x < -0.02 {
				m.ttHold = Rate * 6 / 10 / BlockFrames
				break
			}
		}
	}
	m.airTarget = 1
	if m.micTarget > 0 || m.ttHold > 0 {
		m.airTarget = m.Duck
	}
	if m.ttHold > 0 {
		m.ttHold--
	}
	const rampStep = 1.0 / (0.15 * Rate)
	for i := 0; i < BlockSamples; i += 2 {
		l, r := m.air[i]*m.airGain, m.air[i+1]*m.airGain
		var ml, mr, tl, tr float32
		if micBlock != nil {
			ml, mr = micBlock[i]*m.micGain, micBlock[i+1]*m.micGain
		}
		if ttBlock != nil {
			tl, tr = ttBlock[i]*m.ttGain, ttBlock[i+1]*m.ttGain
		}
		m.program[i], m.program[i+1] = softClip(l+ml+tl), softClip(r+mr+tr)
		// The send mix: everything except TeamTalk itself.
		m.send[i], m.send[i+1] = softClip((l+ml)*m.sendGain), softClip((r+mr)*m.sendGain)
		monL, monR := l, r
		if m.ttMonitor {
			monL, monR = monL+tl, monR+tr
		}
		if m.MonitorMic {
			monL, monR = monL+ml, monR+mr
		}
		m.monitor[i], m.monitor[i+1] = softClip(monL), softClip(monR)
		m.airGain = approach(m.airGain, m.airTarget, rampStep)
		m.micGain = approach(m.micGain, m.micTarget, rampStep)
		m.ttGain = approach(m.ttGain, m.ttGainTarget, rampStep)
		m.sendGain = approach(m.sendGain, m.sendGainTarget, rampStep)
	}
	for i := range m.cue {
		m.cue[i] = softClip(m.cue[i])
	}
	if m.mic != nil && m.micGain == 0 && m.micTarget == 0 {
		m.mic.Close()
		m.mic = nil
	}
}

func toBytes(s []float32) []byte {
	b := make([]byte, len(s)*2)
	for i, x := range s {
		if x > 1 {
			x = 1
		} else if x < -1 {
			x = -1
		}
		binary.LittleEndian.PutUint16(b[i*2:], uint16(int16(x*32767)))
	}
	return b
}

// airStallAfter is how long the air output may refuse sound before the audio
// loop stops waiting for it.
const airStallAfter = 500 * time.Millisecond

// Run is the audio loop. The sound card sets the pace; if there is no sound
// card output, or it has stopped taking sound, a timer does, so the stream
// and recordings keep running.
func (m *Mixer) Run() {
	defer close(m.stopped)
	go m.writer(m.airCh, &m.airOut, "Air output")
	go m.writer(m.cueCh, &m.cueOut, "Cue output")
	go m.writer(m.ttCh, &m.ttOut, "TeamTalk send")
	blockDur := time.Second * BlockFrames / Rate
	next := time.Now()
	for {
		select {
		case <-m.stop:
			return
		default:
		}
		m.render()

		m.mu.Lock()
		if len(m.sinks) > 0 {
			pb := toBytes(m.program)
			for s := range m.sinks {
				select {
				case s.ch <- pb:
				default:
					s.Dropped.Add(1)
				}
			}
		}
		m.mu.Unlock()

		select {
		case m.cueCh <- toBytes(m.cue):
		default:
		}
		if m.ttOut.Load() != nil {
			select {
			case m.ttCh <- toBytes(m.send):
			default:
			}
		}

		if m.airOut.Load() != nil && m.sendAir(toBytes(m.monitor)) {
			next = time.Now()
			continue
		}
		next = next.Add(blockDur)
		d := time.Until(next)
		if d < -200*time.Millisecond {
			next = time.Now()
		} else if d > 0 {
			time.Sleep(d)
		}
	}
}

// sendAir hands one block to the air output's writer. Normally it waits for
// the sound card, which is what sets the pace. If the card takes nothing for
// airStallAfter (a hung Bluetooth or USB device, for example), it stops
// waiting and reports false, so the caller keeps time by the clock and
// listeners do not get silence because the local speakers failed.
func (m *Mixer) sendAir(b []byte) bool {
	if m.airStalled {
		select {
		case m.airCh <- b:
			m.airStalled = false
			m.notice("Air output is taking sound again.")
			return true
		default:
			return false
		}
	}
	t := time.NewTimer(airStallAfter)
	defer t.Stop()
	select {
	case m.airCh <- b:
		return true
	case <-m.stop:
		return false
	case <-t.C:
		m.airStalled = true
		m.notice("Air output has stopped taking sound. The stream and recordings carry on.")
		return false
	}
}

func (m *Mixer) writer(ch <-chan []byte, target *atomic.Pointer[pipeOut], name string) {
	for {
		select {
		case <-m.stop:
			return
		case b := <-ch:
			if out := target.Load(); out != nil {
				if _, err := out.w.Write(b); err != nil {
					if target.CompareAndSwap(out, nil) {
						m.notice(name + " lost. Retrying.")
					}
					out.Close()
				}
			}
		}
	}
}

// TTSettings are the operator's TeamTalk controls.
type TTSettings struct {
	OnAir, Send, Duck, Monitor bool
	Recv, SendLevel            float32
}

func (m *Mixer) SetTT(s TTSettings) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ttGainTarget, m.sendGainTarget = 0, 0
	if s.OnAir {
		m.ttGainTarget = s.Recv
	}
	if s.Send {
		m.sendGainTarget = s.SendLevel
	}
	m.ttDuck, m.ttMonitor = s.Duck, s.Monitor
}

// OpenTT connects the audio paths to TeamTalk's private devices.
func (m *Mixer) OpenTT() error {
	in, err := openMic(ttInSource, "Callers")
	if err != nil {
		return err
	}
	out, err := openOut(ttOutSink, "Send", 40)
	if err != nil {
		in.Close()
		return err
	}
	m.mu.Lock()
	old := m.ttIn
	m.ttIn = in
	m.mu.Unlock()
	if old != nil {
		old.Close()
	}
	if o := m.ttOut.Swap(out); o != nil {
		o.Close()
	}
	return nil
}

func (m *Mixer) CloseTT() {
	m.mu.Lock()
	in := m.ttIn
	m.ttIn = nil
	m.ttHold = 0
	m.mu.Unlock()
	if in != nil {
		in.Close()
	}
	if o := m.ttOut.Swap(nil); o != nil {
		o.Close()
	}
}

// TTHealthy reports whether both TeamTalk paths are still running.
func (m *Mixer) TTHealthy() bool {
	m.mu.Lock()
	in := m.ttIn
	m.mu.Unlock()
	return in != nil && !in.dead.Load() && m.ttOut.Load() != nil
}

func (m *Mixer) OpenAir(device string) error {
	out, err := openOut(device, "Air", 100)
	if err != nil {
		return fmt.Errorf("air output: %w", err)
	}
	if old := m.airOut.Swap(out); old != nil {
		old.Close()
	}
	return nil
}

func (m *Mixer) OpenCue(device string) error {
	out, err := openOut(device, "Cue", 100)
	if err != nil {
		return fmt.Errorf("cue output: %w", err)
	}
	if old := m.cueOut.Swap(out); old != nil {
		old.Close()
	}
	return nil
}

func (m *Mixer) AirOpen() bool { return m.airOut.Load() != nil }
func (m *Mixer) CueOpen() bool { return m.cueOut.Load() != nil }

func (m *Mixer) Add(v *Voice) {
	m.mu.Lock()
	m.voices = append(m.voices, v)
	m.mu.Unlock()
}

// Remove silently stops a voice, with no ended event.
func (m *Mixer) Remove(v *Voice) {
	m.mu.Lock()
	for i, x := range m.voices {
		if x == v {
			m.voices = append(m.voices[:i], m.voices[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
	v.Close()
}

// Arm makes next start when cur reaches atFrame frames played, or ends. It
// reports false if cur has already finished.
func (m *Mixer) Arm(cur, next *Voice, atFrame int64, fade float64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, v := range m.voices {
		if v == cur {
			cur.armed, cur.armAt, cur.armFade = next, atFrame, fade
			return true
		}
	}
	return false
}

// IsArmed reports whether next is still waiting on cur.
func (m *Mixer) IsArmed(cur, next *Voice) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cur.armed == next
}

// Disarm cancels Arm. It reports false if next has already started.
func (m *Mixer) Disarm(cur, next *Voice) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur.armed != next {
		return false
	}
	cur.armed = nil
	return true
}

func (m *Mixer) Fade(v *Voice, secs float64) {
	m.mu.Lock()
	v.fade(secs)
	m.mu.Unlock()
}

func (m *Mixer) FadeBus(bus Bus, secs float64) {
	m.mu.Lock()
	for _, v := range m.voices {
		if v.Bus == bus {
			v.armed = nil
			v.fade(secs)
		}
	}
	m.mu.Unlock()
}

// CountBus reports how many voices are sounding on a bus.
func (m *Mixer) CountBus(bus Bus) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, v := range m.voices {
		if v.Bus == bus {
			n++
		}
	}
	return n
}

// MicDead reports whether the microphone was opened but its capture has
// stopped, for example because it was unplugged.
func (m *Mixer) MicDead() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mic != nil && m.mic.dead.Load()
}

// DropMic closes the microphone at once and lets the music come back up.
func (m *Mixer) DropMic() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mic != nil {
		m.mic.Close()
		m.mic = nil
	}
	m.micTarget, m.micGain = 0, 0
}

// SetMic opens or closes the microphone, ducking the music while it is open.
func (m *Mixer) SetMic(open bool, device string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if open {
		if m.mic != nil && m.mic.dead.Load() {
			m.mic.Close()
			m.mic = nil
		}
		if m.mic == nil {
			mic, err := openMic(device, "Mic")
			if err != nil {
				return err
			}
			m.mic = mic
		}
		m.micTarget = 1
		return nil
	}
	m.micTarget = 0
	return nil
}

func (m *Mixer) SetOptions(duck float32, monitorMic bool) {
	m.mu.Lock()
	m.Duck, m.MonitorMic = duck, monitorMic
	m.mu.Unlock()
}

func (m *Mixer) AddSink() *Sink {
	s := &Sink{ch: make(chan []byte, 256)}
	m.mu.Lock()
	m.sinks[s] = struct{}{}
	m.mu.Unlock()
	return s
}

func (m *Mixer) RemoveSink(s *Sink) {
	m.mu.Lock()
	delete(m.sinks, s)
	m.mu.Unlock()
}

// Shutdown stops the audio loop and every voice.
func (m *Mixer) Shutdown() {
	close(m.stop)
	<-m.stopped
	m.mu.Lock()
	for _, v := range m.voices {
		v.Close()
	}
	if m.mic != nil {
		m.mic.Close()
	}
	if m.ttIn != nil {
		m.ttIn.Close()
	}
	m.mu.Unlock()
	if o := m.ttOut.Load(); o != nil {
		o.Close()
	}
	if o := m.airOut.Load(); o != nil {
		o.Close()
	}
	if o := m.cueOut.Load(); o != nil {
		o.Close()
	}
}
