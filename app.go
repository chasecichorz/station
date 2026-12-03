package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Item is one entry in the playlist.
type Item struct{ Track *Track }

// Playing is the current main track.
type Playing struct {
	Item  *Item
	Voice *Voice
	Start time.Time
}

// View is a list the operator arrows through.
type View struct {
	Name   string
	Len    func() int
	Row    func(int) string
	Cursor int
	Key    func(string) bool
}

type prompt struct {
	buf  []byte
	done func(string)
}

// Tool is the track tool: private preview with mark setting.
type Tool struct {
	Track  *Track
	Voice  *Voice
	Pos    float64
	Paused bool
}

type undoEntry struct {
	item   *Item
	index  int
	isNext bool
}

// App owns all program state. Everything runs on one loop, so nothing here
// needs locks.
type App struct {
	dir  string
	cfg  *Config
	term *Term
	lib  *Library
	mix  *Mixer

	input chan []byte
	post  chan func()
	quit  bool

	playlist []*Item
	next     *Item
	current  *Playing
	armed    *Item
	armedV   *Voice
	undo     *undoEntry

	automation bool
	micOpen    bool
	micSince   time.Time
	micWarned  time.Time
	micRetried time.Time // When a stopped microphone was last reopened.

	view, plView, libView, cartView, helpView, logView, optView *View
	results                                                     []*Track
	log                                                         []string

	scr         Screen
	msg         string
	headerFocus bool
	tabs        []*View
	ttView      *View
	optRows     []Setting
	ttLinked    bool
	ttBusy      bool
	ttRouting   bool
	ttStatus    TTStatus
	ttRouteAt   time.Time

	prompt     *prompt
	pendingKey func(string)
	tool       *Tool

	carts      map[string]string
	cartVoices map[string]*Voice

	stream      *Encoder
	recorders   []*Encoder
	recAuto     bool
	recView     *View
	recWarned   time.Time
	recDropped  int64
	titleSeq    atomic.Int64
	titleFailed bool

	// The stream encoder's goroutine reads streamAuthInURL.
	streamAuthInURL atomic.Bool
	streamDropped   int64
	streamLossy     bool
	streamLossAt    time.Time

	airRetry, cueRetry, ttRetry retrier
	ttFixing                    bool
	noticeAt                    map[string]time.Time
	saveFailed, logFailed       bool

	everPlayed   bool
	deadSince    time.Time
	deadWarned   time.Time
	endWarned    *Voice
	introWarned  *Voice
	stateDirty   bool
	stateSaved   time.Time
	lastMinute   string
	schedLast    time.Time
	scheduleText string
	rules        []*Rule
	retryAt      time.Time
	scanning     bool
}

func NewApp(dir string, cfg *Config, term *Term) *App {
	a := &App{dir: dir, cfg: cfg, term: term, lib: OpenLibrary(dir), mix: NewMixer(),
		input: make(chan []byte, 16), post: make(chan func(), 64),
		carts: map[string]string{}, cartVoices: map[string]*Voice{}}
	a.buildViews()
	a.view = a.plView
	return a
}

// --- speaking ---

// record puts a message on the bottom row and in the history tab.
func (a *App) record(s string) {
	a.msg = s
	a.log = append(a.log, time.Now().Format("15:04:05")+" "+s)
	if len(a.log) > 500 {
		a.log = a.log[len(a.log)-500:]
	}
}

func (a *App) speak(s string) {
	cmd := exec.Command("spd-say", "-P", "message", "--", s)
	if cmd.Start() == nil {
		go cmd.Wait()
	}
}

// say reports an event. Moving through lists needs no speech from us, since
// the screen reader follows the cursor.
func (a *App) say(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	a.record(s)
	if a.cfg.Str("speak_messages") == "all" {
		a.speak(s)
	}
}

// alert reports something urgent and beeps on the cue output, so it is noticed
// even while typing.
func (a *App) alert(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	a.record(s)
	a.mix.Add(NewToneVoice(880, 180))
	if a.cfg.Str("speak_messages") != "off" {
		a.speak(s)
	}
}

// render paints the current tab. Row 0 or 1 holds the tab title, alternating
// so that each Tab press lands the cursor on a different line and is read.
func (a *App) render() {
	if a.prompt != nil || a.quit {
		return
	}
	h, _ := a.scr.Size()
	if h < 5 {
		h = 5
	}
	lines := make([]string, h)
	v := a.view
	listRows := h - 3
	n := v.Len()
	page := 0
	if n > 0 {
		page = v.Cursor / listRows * listRows
	}
	for i := 0; i < listRows && page+i < n; i++ {
		lines[2+i] = v.Row(page + i)
	}
	if n == 0 {
		lines[2] = "Empty."
	}
	hdrRow, hdr := 0, v.Name+". "
	for i, t := range a.tabs {
		if t == v {
			hdrRow = i % 2
			hdr = fmt.Sprintf("%s tab, %d of %d. ", v.Name, i+1, len(a.tabs))
		}
	}
	if n > 0 {
		hdr += fmt.Sprintf("%d items. Selected: %s", n, v.Row(v.Cursor))
	} else {
		hdr += "Empty."
	}
	lines[hdrRow] = hdr
	lines[h-1] = a.msg
	row := 2 + v.Cursor - page
	switch {
	case a.pendingKey != nil:
		row = h - 1
	case a.headerFocus:
		row = hdrRow
	}
	a.scr.Draw(lines, row, 0)
}

func fmtDur(sec float64) string {
	if sec < 0 {
		sec = 0
	}
	s := int(sec + 0.5)
	if s < 60 {
		if s == 1 {
			return "1 second"
		}
		return fmt.Sprintf("%d seconds", s)
	}
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

func onOff(b bool, on, off string) string {
	if b {
		return on
	}
	return off
}

// --- typed answers and single-key questions ---

func (a *App) ask(question string, done func(string)) {
	a.prompt = &prompt{done: done}
	a.term.Line()
	a.scr.PromptLine(question)
}

// askSecret is ask for passwords: what is typed is not shown, so a screen
// reader does not read it out, perhaps next to an open microphone.
func (a *App) askSecret(question string, done func(string)) {
	a.prompt = &prompt{done: done}
	a.term.Secret()
	a.scr.PromptLine(question)
}

func (a *App) finishPrompt(line string) {
	done := a.prompt.done
	a.prompt = nil
	a.term.Raw()
	a.scr.EndPrompt()
	done(strings.TrimSpace(line))
}

// onInput takes what readInput sent. nil means the terminal has gone, which
// quits. An empty chunk is Ctrl+D at a typed question: it cancels the
// question, and anywhere else it is ignored, so it can never end a broadcast.
func (a *App) onInput(b []byte) {
	if b == nil {
		if a.prompt != nil {
			a.finishPrompt("")
		}
		a.quit = true
		return
	}
	if a.prompt != nil {
		if len(b) == 0 {
			a.finishPrompt("")
			return
		}
		a.prompt.buf = append(a.prompt.buf, b...)
		if i := strings.IndexByte(string(a.prompt.buf), '\n'); i >= 0 {
			a.finishPrompt(string(a.prompt.buf[:i]))
		}
		return
	}
	if len(b) == 0 {
		return
	}
	for _, k := range decodeKeys(b) {
		a.key(k)
		if a.prompt != nil || a.quit {
			return
		}
	}
}

// --- main loop ---

func (a *App) Run() {
	a.scr.Open()
	go readInput(a.input)
	go a.mix.Run()
	a.applyAudioOptions()
	a.openOutputs()
	a.loadCarts()
	a.applyTT()
	a.say("Station ready. Automation is off. Tab moves between tabs. Press h for help.")
	a.restoreState()
	a.startScan(false)
	if a.cfg.Bool("tt_link") {
		a.setTTLink(true)
	}

	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for !a.quit {
		select {
		case b := <-a.input:
			a.onInput(b)
		case f := <-a.post:
			f()
		case e := <-a.mix.Events:
			a.onEvent(e)
		case s := <-a.mix.Notice:
			a.onNotice(s, time.Now())
		case now := <-tick.C:
			a.tick(now)
		}
		a.render()
	}
	a.shutdown()
}

// onNotice passes on a message from the audio loop. The same message is not
// repeated within a minute, so a device that keeps failing does not fill the
// operator's ears.
func (a *App) onNotice(s string, now time.Time) {
	if a.noticeAt == nil {
		a.noticeAt = map[string]time.Time{}
	}
	if last, ok := a.noticeAt[s]; ok && now.Sub(last) < remindEvery {
		return
	}
	a.noticeAt[s] = now
	a.alert("%s", s)
}

func (a *App) shutdown() {
	a.saveState()
	if a.stream != nil {
		a.stream.Stop()
	}
	os.Remove(a.streamHeadersPath())
	for _, r := range a.recorders {
		r.Stop()
	}
	a.mix.Shutdown()
	if a.ttLinked {
		ttDestroy()
	}
	a.scr.Close()
	fmt.Println("Station closed.")
}

func (a *App) openOutputs() {
	if err := a.mix.OpenAir(a.cfg.Str("air_device")); err != nil {
		a.alert("%v", err)
	}
	if err := a.mix.OpenCue(a.cfg.Str("cue_device")); err != nil {
		a.alert("%v", err)
	}
}

func (a *App) applyAudioOptions() {
	a.mix.SetOptions(float32(a.cfg.Num("mic_duck")/100), a.cfg.Bool("monitor_mic"))
}

// --- keys ---

func (a *App) key(k string) {
	if a.pendingKey != nil {
		f := a.pendingKey
		a.pendingKey = nil
		f(k)
		return
	}
	if a.headerFocus && k == "enter" {
		a.headerFocus = false // Enter only steps into the list, never plays.
		return
	}
	if a.tool != nil && a.toolKey(k) {
		return
	}
	if a.navKey(k) {
		return
	}
	if a.view.Key != nil && a.view.Key(k) {
		return
	}
	a.globalKey(k)
}

func (a *App) navKey(k string) bool {
	n := a.view.Len()
	move := 0
	switch k {
	case "up":
		move = -1
	case "down":
		move = 1
	case "pageup":
		move = -10
	case "pagedown":
		move = 10
	case "home":
		move = -n
	case "end":
		move = n
	default:
		return false
	}
	if a.headerFocus {
		a.headerFocus = false
		if k == "up" || k == "down" {
			return true // Land on the selected line without moving it.
		}
	}
	if n == 0 {
		a.say("Empty.")
		return true
	}
	c := a.view.Cursor + move
	if c < 0 {
		c = 0
	}
	if c >= n {
		c = n - 1
	}
	if c == a.view.Cursor && (k == "up" || k == "down" || k == "pageup" || k == "pagedown") {
		a.say("%s of list.", onOff(move < 0, "Top", "Bottom"))
		return true
	}
	a.view.Cursor = c
	return true
}

// open shows a tab with the cursor on its title line, so it is announced.
// Down or Enter then step into its list.
func (a *App) open(v *View) {
	a.view = v
	if v == a.libView && len(a.results) == 0 {
		a.results = a.lib.Search("")
	}
	if v == a.logView {
		v.Cursor = max(0, len(a.log)-1)
	}
	if n := v.Len(); v.Cursor >= n {
		v.Cursor = max(0, n-1)
	}
	a.headerFocus = true
}

func (a *App) switchTab(d int) {
	for i, t := range a.tabs {
		if t == a.view {
			a.open(a.tabs[(i+d+len(a.tabs))%len(a.tabs)])
			return
		}
	}
}

func (a *App) globalKey(k string) {
	if _, ok := cartIndex(k); ok && len(k) > 1 {
		a.pressCart(k)
		return
	}
	switch k {
	case "tab":
		a.switchTab(1)
	case "shifttab":
		a.switchTab(-1)
	case "T":
		a.toggleTTLink()
	case " ":
		a.startNext()
	case "s":
		a.stop(a.cfg.Num("stop_fade"))
	case "S":
		a.stop(0)
	case "a":
		a.setAutomation(!a.automation)
	case "m":
		a.toggleMic()
	case "t":
		a.sayRemaining()
	case "k":
		a.say("%s.", time.Now().Format("3:04:05 PM, Monday, January 2"))
	case "n":
		a.sayNext()
	case "w":
		a.sayStatus()
	case "b":
		a.sayBacktime()
	case "e":
		a.toggleStream()
	case "r":
		a.toggleRecord()
	case "p", "esc":
		a.open(a.plView)
	case "f":
		a.ask("Search library, Enter alone cancels:", a.search)
	case "g":
		a.open(a.cartView)
	case "h", "?":
		a.open(a.helpView)
	case "l":
		a.open(a.logView)
	case "o":
		a.open(a.optView)
	case "R":
		a.startScan(true)
	case "Q":
		a.confirmQuit()
	default:
		if len(k) == 1 {
			a.say("%s is not a command here. Press h for help.", keyName(k))
		}
	}
}

func keyName(k string) string {
	if k == " " {
		return "Space"
	}
	return k
}

func (a *App) confirmQuit() {
	msg := "Quit?"
	if a.current != nil || a.stream != nil || len(a.recorders) > 0 || a.micOpen {
		msg = "You are on the air. Quit and stop everything?"
	}
	a.say("%s Press y to quit, any other key to stay.", msg)
	a.pendingKey = func(k string) {
		if k == "y" || k == "Y" {
			a.quit = true
			return
		}
		a.say("Staying.")
	}
}

// --- playback ---

func (a *App) following(it *Item) *Item {
	for i, x := range a.playlist {
		if x == it && i+1 < len(a.playlist) {
			return a.playlist[i+1]
		}
	}
	return nil
}

func (a *App) indexOf(it *Item) int {
	for i, x := range a.playlist {
		if x == it {
			return i
		}
	}
	return -1
}

func (a *App) outPoint(t *Track) float64 {
	if m := a.lib.Marks(t.Path); m.Segue > 0 {
		return m.Segue
	}
	return t.Duration
}

func (a *App) remaining() float64 {
	if a.current == nil {
		return 0
	}
	return a.outPoint(a.current.Item.Track) - a.current.Voice.Position()
}

func (a *App) newAirVoice(it *Item) (*Voice, error) {
	if _, err := os.Stat(it.Track.Path); err != nil {
		return nil, fmt.Errorf("file is missing")
	}
	return NewFileVoice(it.Track.Path, a.lib.Marks(it.Track.Path).Start, BusAir, it)
}

func (a *App) disarm() {
	if a.armedV == nil {
		a.armed = nil
		return
	}
	if a.current != nil && a.mix.Disarm(a.current.Voice, a.armedV) {
		a.armedV.Close()
	} else {
		// The mixer started it at this very moment, so silence it.
		a.armedV.Tag = nil
		a.mix.Fade(a.armedV, 0)
	}
	a.armed, a.armedV = nil, nil
}

// play puts an item on the air now, fading out whatever was playing.
func (a *App) play(it *Item) bool {
	v, err := a.newAirVoice(it)
	if err != nil {
		a.alert("Cannot play %s: %v.", it.Track.Name(), err)
		return false
	}
	a.disarm()
	if a.current != nil {
		a.mix.Fade(a.current.Voice, a.cfg.Num("stop_fade"))
	}
	a.mix.Add(v)
	a.current = &Playing{Item: it, Voice: v, Start: time.Now()}
	a.next = a.following(it)
	a.everPlayed = true
	a.stateDirty = true
	a.learnLength(it)
	return true
}

// learnLength reads the length and tags of a track that was restored while
// its file could not be reached, now that it can.
func (a *App) learnLength(it *Item) {
	if it.Track.Duration > 0 {
		return
	}
	path := it.Track.Path
	go func() {
		t, err := Probe(path)
		if err != nil || t.Duration <= 0 {
			return
		}
		a.post <- func() {
			if it.Track.Path == path && it.Track.Duration <= 0 {
				it.Track = t
			}
		}
	}()
}

func (a *App) startNext() {
	if a.next == nil {
		a.say("Nothing next. The playlist has finished.")
		return
	}
	it := a.next
	for !a.play(it) {
		it = a.following(it)
		if it == nil {
			a.next = nil
			return
		}
	}
}

func (a *App) stop(fade float64) {
	a.disarm()
	wasPlaying := a.current != nil || a.mix.CountBus(BusAir) > 0
	a.current = nil
	a.mix.FadeBus(BusAir, fade)
	if !wasPlaying {
		a.say("Nothing is playing.")
		return
	}
	a.say("Stopped%s.", onOff(fade > 0, " with fade", ""))
	a.sendIdleTitle()
	if a.automation {
		a.automation = false
		a.say("Automation is now off.")
	}
}

func (a *App) setAutomation(on bool) {
	a.automation = on
	a.say("Automation %s.", onOff(on, "on", "off"))
	if on && a.current == nil {
		a.startNext()
	}
}

func (a *App) toggleMic() {
	if !a.micOpen {
		if err := a.mix.SetMic(true, a.cfg.Str("mic_device")); err != nil {
			a.alert("Microphone failed: %v.", err)
			return
		}
		a.micOpen = true
		a.micSince = time.Now()
		a.micWarned = time.Now()
		a.micRetried = time.Time{}
		a.say("Microphone open.")
		return
	}
	a.mix.SetMic(false, "")
	a.micOpen = false
	a.say("Microphone closed.")
}

// What to do about a microphone that is open but has stopped giving sound.
type micAction int

const (
	micFine micAction = iota
	micReopen
	micGiveUp
)

// micRetryWindow is how soon after a reopen a second failure means the
// microphone is really gone, not a brief hiccup.
const micRetryWindow = 15 * time.Second

// micWatch decides. The first time a microphone stops it is reopened once; if
// it stops again soon after, it is closed so the music comes back up.
func micWatch(dead bool, retried, now time.Time) micAction {
	switch {
	case !dead:
		return micFine
	case retried.IsZero() || now.Sub(retried) >= micRetryWindow:
		return micReopen
	}
	return micGiveUp
}

// checkMic notices a microphone that has died while open: unplugged, or its
// device gone. Without this Station would go on saying it is open, with the
// music turned down and nobody heard.
func (a *App) checkMic(now time.Time) {
	if !a.micOpen {
		return
	}
	switch micWatch(a.mix.MicDead(), a.micRetried, now) {
	case micReopen:
		a.micRetried = now
		if err := a.mix.SetMic(true, a.cfg.Str("mic_device")); err == nil {
			a.alert("The microphone stopped. Trying it again. You may not be heard.")
			return
		}
		fallthrough
	case micGiveUp:
		a.mix.DropMic()
		a.micOpen = false
		a.alert("Microphone lost. It is closed and the music is back up. Check the microphone, then press m to open it again.")
	}
}

func (a *App) onEvent(e Event) {
	v := e.Voice
	switch e.Kind {
	case EvStarted:
		if it, ok := v.Tag.(*Item); ok {
			if v == a.armedV {
				a.current = &Playing{Item: it, Voice: v, Start: time.Now()}
				a.armed, a.armedV = nil, nil
				a.next = a.following(it)
				a.stateDirty = true
				a.learnLength(it)
			}
			a.announceStart(it)
		}
	case EvEnded:
		if a.tool != nil && a.tool.Voice == v {
			a.tool.Voice = nil
			a.tool.Pos = a.tool.Track.Duration
			a.say("End of track. Use the left arrow to go back.")
			return
		}
		if k, ok := v.Tag.(string); ok && a.cartVoices[k] == v {
			delete(a.cartVoices, k)
			return
		}
		if a.current != nil && a.current.Voice == v {
			if a.armedV != nil {
				return // The mixer has already started the next track.
			}
			a.current = nil
			if a.automation {
				if a.next == nil {
					a.alert("Playlist finished. Nothing is left to play.")
					a.sendIdleTitle()
					return
				}
				a.startNext()
				return
			}
			a.sendIdleTitle()
			if a.next != nil {
				a.say("Track finished. Next: %s. Press Space to start it.", a.next.Track.Name())
			} else {
				a.say("Track finished. The playlist is empty from here.")
			}
		}
	}
}

func (a *App) announceStart(it *Item) {
	t := it.Track
	msg := "On air: " + t.Name() + ", " + fmtDur(t.Duration) + "."
	if m := a.lib.Marks(t.Path); m.Intro > 0 {
		msg += " Intro " + fmtDur(m.Intro) + "."
	}
	if a.next != nil {
		msg += " Next: " + a.next.Track.Name() + "."
	}
	a.say("%s", msg)
	a.writePlayLog(t)
	a.sendTrackTitle(t)
}

func (a *App) writePlayLog(t *Track) {
	dir := filepath.Join(a.dir, "playlog")
	os.MkdirAll(dir, 0o755)
	now := time.Now()
	f, err := os.OpenFile(filepath.Join(dir, now.Format("2006-01-02")+".txt"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		_, err = fmt.Fprintf(f, "%s\t%s\t%s\t%s\n", now.Format("15:04:05"), t.Name(), fmtDur(t.Duration), t.Path)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil && !a.logFailed {
		a.alert("The play log could not be written: %v. Is the disk full?", err)
	}
	a.logFailed = err != nil
}

// --- timed work ---

func (a *App) tick(now time.Time) {
	a.updateArm()
	a.checkMic(now)
	a.checkAlarms(now)
	a.checkSchedule(now)
	if a.ttLinked && !a.ttRouting && !a.ttRouteAt.After(now) {
		a.ttRouteAt = now.Add(2 * time.Second)
		a.runRoute()
	}
	if !a.retryAt.After(now) {
		a.retryAt = now.Add(5 * time.Second)
		a.retryOutputs(now)
	}
	a.checkStream(now)
	a.checkRecorders(now)
	if a.stateDirty && now.Sub(a.stateSaved) > 2*time.Second {
		a.saveState()
	}
}

// retrier spaces out attempts to bring something back, and knows whether the
// operator has already been told it is down.
type retrier struct {
	delay   time.Duration
	next    time.Time
	lastTry time.Time
	down    bool
}

// due reports whether it is time for another attempt.
func (r *retrier) due(now time.Time) bool { return !now.Before(r.next) }

// tried records an attempt. first is true for the first one of an outage,
// which is when the operator should be told.
func (r *retrier) tried(now time.Time) (first bool) {
	first = !r.down
	r.delay = nextBackoff(r.delay)
	r.next, r.lastTry, r.down = now.Add(r.delay), now, true
	return first
}

// settleTime is how long something must stay up after an attempt before it
// counts as back. A device that is gone lets us open it and then fails.
const settleTime = 8 * time.Second

// healthy is called while the thing is working. It reports true once, when
// it has stayed up long enough after an outage to say so.
func (r *retrier) healthy(now time.Time) (restored bool) {
	if r.down && now.Sub(r.lastTry) >= settleTime {
		*r = retrier{}
		return true
	}
	return false
}

// retryOutputs brings back sound devices that have dropped out. Each one is
// tried after 5 seconds, then 10, 20, 40 and every 60, and is announced once
// when it goes and once when it is back.
func (a *App) retryOutputs(now time.Time) {
	a.retryTT(now)
	a.retryOut(now, &a.airRetry, "Air output", a.cfg.Str("air_device"), a.mix.AirOpen, a.mix.OpenAir)
	a.retryOut(now, &a.cueRetry, "Cue output", a.cfg.Str("cue_device"), a.mix.CueOpen, a.mix.OpenCue)
}

func (a *App) retryOut(now time.Time, r *retrier, name, device string, isOpen func() bool, open func(string) error) {
	if device == "none" {
		*r = retrier{}
		return
	}
	if isOpen() {
		if r.healthy(now) {
			a.say("%s restored.", name)
		}
		return
	}
	if !r.due(now) {
		return
	}
	first := r.tried(now)
	if err := open(device); err != nil && first {
		a.alert("%v. Retrying.", err)
	}
}

// retryTT reconnects the TeamTalk link. The two private devices are made
// again first, because a restart of the sound system removes them.
func (a *App) retryTT(now time.Time) {
	if !a.ttLinked || a.ttBusy {
		return
	}
	if a.mix.TTHealthy() {
		if a.ttRetry.healthy(now) {
			a.say("TeamTalk audio restored.")
		}
		return
	}
	if a.ttFixing || !a.ttRetry.due(now) {
		return
	}
	if a.ttRetry.tried(now) {
		a.alert("TeamTalk audio lost. Reconnecting.")
	}
	a.ttFixing = true
	go func() {
		err := ttCreate()
		a.post <- func() {
			a.ttFixing = false
			if !a.ttLinked {
				return
			}
			if err == nil {
				err = a.mix.OpenTT()
			}
			if err != nil {
				a.record(fmt.Sprintf("TeamTalk audio could not reconnect: %v.", err))
			}
		}
	}()
}

// updateArm prepares the next track shortly before it is needed. Working it
// out fresh each tick means playlist edits take effect by themselves.
func (a *App) updateArm() {
	// A track whose length is not known cannot be timed. It plays to its
	// end, and the end starts the next one.
	var want *Item
	if a.automation && a.current != nil && a.next != nil &&
		armable(a.outPoint(a.current.Item.Track)) && a.remaining() <= 12 {
		want = a.next
	}
	if want == a.armed {
		return
	}
	if a.armedV != nil && a.current != nil && !a.mix.IsArmed(a.current.Voice, a.armedV) {
		return // It has just started; the started event will settle things.
	}
	a.disarm()
	if want == nil {
		return
	}
	v, err := a.newAirVoice(want)
	if err != nil {
		a.alert("Skipping %s: %v.", want.Track.Name(), err)
		a.next = a.following(want)
		return
	}
	t := a.current.Item.Track
	cur := a.current.Voice
	out := a.outPoint(t)
	fade := 0.0
	if a.lib.Marks(t.Path).Segue == 0 {
		fade = a.cfg.Num("crossfade")
		out -= fade
	}
	at := int64((out - cur.Offset) * Rate)
	if !a.mix.Arm(cur, v, at, fade) {
		v.Close()
		return
	}
	a.armed, a.armedV = want, v
}

// armable reports whether a track's out point can be used to time the next
// track. ffprobe gives no length for some files, which shows up as zero.
func armable(outPoint float64) bool { return outPoint > 0 }

func (a *App) checkAlarms(now time.Time) {
	live := !a.automation || a.micOpen
	if c := a.current; c != nil {
		if s := a.cfg.Num("end_alarm"); live && s > 0 && c.Voice != a.endWarned {
			if r := a.remaining(); r <= s && r > 0 {
				a.endWarned = c.Voice
				msg := fmtDur(r) + " left."
				if a.next != nil {
					msg += " Next: " + a.next.Track.Name() + "."
				}
				a.alert("%s", msg)
			}
		}
		m := a.lib.Marks(c.Item.Track.Path)
		if s := a.cfg.Num("intro_alarm"); m.Intro > 0 && s > 0 && c.Voice != a.introWarned {
			if left := m.Intro - c.Voice.Position(); left <= s && left > 0 {
				a.introWarned = c.Voice
				a.alert("Intro ends in %s.", fmtDur(left))
			}
		}
	}
	if s := a.cfg.Num("mic_alarm"); a.micOpen && s > 0 && now.Sub(a.micWarned).Seconds() >= s {
		a.micWarned = now
		a.alert("Microphone has been open for %s.", fmtDur(now.Sub(a.micSince).Seconds()))
	}
	silent := a.everPlayed && !a.micOpen && a.current == nil && a.mix.CountBus(BusAir) == 0
	if !silent {
		a.deadSince = time.Time{}
		return
	}
	if a.deadSince.IsZero() {
		a.deadSince = now
		a.deadWarned = time.Time{}
	}
	s := a.cfg.Num("dead_air")
	if s <= 0 || now.Sub(a.deadSince).Seconds() < s {
		return
	}
	if a.deadWarned.IsZero() || now.Sub(a.deadWarned) >= 30*time.Second {
		a.deadWarned = now
		a.alert("Dead air for %s.", fmtDur(now.Sub(a.deadSince).Seconds()))
	}
}

// lateLimit is how late a scheduled event may still run. Older ones are
// counted as missed and reported, not run long after their time.
const lateLimit = 10 * time.Minute

func (a *App) checkSchedule(now time.Time) {
	stamp := now.Format("2006-01-02 15:04")
	if stamp == a.lastMinute && !now.Before(a.schedLast) {
		return
	}
	a.lastMinute = stamp
	b, err := os.ReadFile(filepath.Join(a.dir, "schedule.txt"))
	if err != nil {
		a.rules, a.scheduleText = nil, ""
		a.schedLast = now
		return
	}
	if text := string(b); text != a.scheduleText {
		// Keep each rule's memory of what it last ran across an edit.
		ran := map[string]time.Time{}
		for _, r := range a.rules {
			ran[r.Line] = r.lastDue
		}
		a.scheduleText = text
		var errs []string
		a.rules, errs = parseSchedule(text)
		for _, r := range a.rules {
			r.lastDue = ran[r.Line]
		}
		for _, e := range errs {
			a.alert("Schedule file problem, %s.", e)
		}
		a.say("Schedule loaded with %d entries.", len(a.rules))
	}
	after := a.schedLast
	a.schedLast = now
	if after.IsZero() {
		return // Do not fire a rule just because the program was started.
	}
	run, missed := dueRules(a.rules, after, now)
	for _, r := range run {
		a.runRule(r)
	}
	if missed > 0 {
		a.alert("%d scheduled events were missed, because the clock jumped or the computer was asleep.", missed)
	}
}

// dueRules lists the rules that came due after the last check and up to now,
// each once however many times it came due. A rule already run for that time
// is left out, so the clock going back (an adjustment, or the end of summer
// time) does not run it twice. Rules more than lateLimit overdue are counted
// in missed.
func dueRules(rules []*Rule, after, now time.Time) (run []*Rule, missed int) {
	for _, r := range rules {
		due, ok := r.LastDue(after, now)
		if !ok || !due.After(r.lastDue) {
			continue
		}
		r.lastDue = due
		if now.Sub(due) > lateLimit {
			missed++
			continue
		}
		run = append(run, r)
	}
	return run, missed
}

func (a *App) runRule(r *Rule) {
	switch r.Action {
	case "cart":
		a.say("Scheduled cart %s.", strings.ToUpper(r.Arg))
		if v := a.cartVoices[r.Arg]; v == nil {
			a.pressCart(r.Arg)
		}
	case "automation":
		if on := r.Arg == "on"; on != a.automation {
			a.say("Scheduled change.")
			a.setAutomation(on)
		}
	case "queue":
		a.resolveAsync([]string{expandHome(r.Arg)}, func(ts []*Track, _ int) {
			if len(ts) == 0 {
				a.alert("Scheduled track is missing: %s.", r.Arg)
				return
			}
			it := &Item{ts[0]}
			pos := len(a.playlist)
			if a.next != nil {
				pos = a.indexOf(a.next)
			}
			a.insertAt(pos, it)
			a.next = it
			a.say("Scheduled track queued next: %s.", ts[0].Name())
		})
	case "load":
		a.say("Scheduled playlist: %s.", filepath.Base(r.Arg))
		a.loadPlaylist(expandHome(r.Arg))
	}
}

// --- information ---

func (a *App) sayRemaining() {
	if a.current == nil {
		a.say("Nothing is playing.")
		return
	}
	t := a.current.Item.Track
	a.say("%s left. Played %s of %s.", fmtDur(a.remaining()), fmtDur(a.current.Voice.Position()), fmtDur(t.Duration))
}

func (a *App) sayNext() {
	if a.next == nil {
		a.say("Nothing next.")
		return
	}
	a.say("Next: %s, %s.", a.next.Track.Name(), fmtDur(a.next.Track.Duration))
}

func (a *App) sayStatus() {
	parts := []string{"Automation " + onOff(a.automation, "on", "off"),
		"microphone " + onOff(a.micOpen, "open", "closed"),
		a.streamWord(),
		onOff(len(a.recorders) > 0, "recording", "not recording")}
	s := strings.Join(parts, ", ") + "."
	if a.current != nil {
		s += " Playing " + a.current.Item.Track.Name() + ", " + fmtDur(a.remaining()) + " left."
	} else {
		s += " Nothing playing."
	}
	if a.next != nil {
		s += " Next: " + a.next.Track.Name() + "."
	}
	a.say("%s", s)
}

// streamWord says where the stream really is: asked for is not the same as
// connected.
func (a *App) streamWord() string {
	switch {
	case a.stream == nil:
		return "not streaming"
	case a.stream.Running():
		return "streaming"
	}
	return "stream not connected yet"
}

// upcoming lists tracks after the current one, in play order.
func (a *App) upcoming() []*Item {
	i := a.indexOf(a.next)
	if a.next == nil || i < 0 {
		return nil
	}
	return a.playlist[i:]
}

func (a *App) sayBacktime() {
	now := time.Now()
	top := now.Truncate(time.Hour).Add(time.Hour)
	t := now
	if a.current != nil {
		t = t.Add(time.Duration(a.remaining() * float64(time.Second)))
	}
	fit, lastEnd := 0, t
	var over *Item
	var overBy time.Duration
	for _, it := range a.upcoming() {
		end := t.Add(time.Duration(a.outPoint(it.Track) * float64(time.Second)))
		if over == nil {
			if end.After(top) {
				over, overBy = it, end.Sub(top)
			} else {
				fit++
				lastEnd = end
			}
		}
		t = end
	}
	total := t.Sub(now).Seconds()
	a.say("Playlist has %s left and ends at %s.", fmtDur(total), t.Format("3:04:05 PM"))
	msg := fmt.Sprintf("At the %s top of the hour: %d more tracks finish, %s short.",
		top.Format("3 PM"), fit, fmtDur(top.Sub(lastEnd).Seconds()))
	if over != nil {
		msg += fmt.Sprintf(" The next one, %s, would run over by %s.", over.Track.Name(), fmtDur(overBy.Seconds()))
	}
	a.say("%s", msg)
}

// --- views ---

func (a *App) buildViews() {
	a.plView = &View{Name: "Playlist", Len: func() int { return len(a.playlist) }, Row: a.plRow, Key: a.plKey}
	a.libView = &View{Name: "Library", Len: func() int { return len(a.results) }, Row: a.libRow, Key: a.libKey}
	a.cartView = &View{Name: "Carts", Len: func() int { return 24 }, Row: a.cartRow, Key: a.cartKey}
	a.ttView = &View{Name: "TeamTalk", Len: func() int { return 8 }, Row: a.ttRow, Key: a.ttKey}
	a.recView = &View{Name: "Recording", Len: func() int { return 2 + len(recFormats) }, Row: a.recRow, Key: a.recKey}
	a.helpView = &View{Name: "Help", Len: func() int { return len(helpLines) },
		Row: func(i int) string { return helpLines[i] }}
	a.logView = &View{Name: "History", Len: func() int { return len(a.log) },
		Row: func(i int) string { return a.log[i] }}
	for _, s := range a.cfg.schema {
		if !strings.HasPrefix(s.Key, "tt_") && !strings.HasPrefix(s.Key, "rec_") {
			a.optRows = append(a.optRows, s)
		}
	}
	a.optView = &View{Name: "Options", Len: func() int { return len(a.optRows) }, Row: a.optRow, Key: a.optKey}
	a.tabs = []*View{a.plView, a.libView, a.cartView, a.ttView, a.recView, a.optView, a.logView, a.helpView}
}

func (a *App) marksText(p string) string {
	m := a.lib.Marks(p)
	s := ""
	if m.Intro > 0 {
		s += " Intro " + fmtDur(m.Intro) + "."
	}
	return s
}

func (a *App) plRow(i int) string {
	it := a.playlist[i]
	tag := ""
	if a.current != nil && a.current.Item == it {
		tag = "Playing: "
	} else if a.next == it {
		tag = "Next: "
	}
	length := fmtDur(it.Track.Duration)
	if it.Track.Duration <= 0 {
		length = "length not known"
	}
	return fmt.Sprintf("%s%s, %s.%s %d of %d.", tag, it.Track.Name(), length,
		a.marksText(it.Track.Path), i+1, len(a.playlist))
}

func (a *App) libRow(i int) string {
	t := a.results[i]
	return fmt.Sprintf("%s, %s.%s %d of %d.", t.Name(), fmtDur(t.Duration), a.marksText(t.Path), i+1, len(a.results))
}

func cartKeyName(i int) string { return "f" + strconv.Itoa(i+1) }

func cartLabel(k string) string {
	n, _ := cartIndex(k)
	if n > 12 {
		return "Shift F" + strconv.Itoa(n-12)
	}
	return "F" + strconv.Itoa(n)
}

func (a *App) cartName(k string) string {
	p := a.carts[k]
	if p == "" {
		return ""
	}
	if t := a.lib.Get(p); t != nil {
		return t.Name()
	}
	return strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
}

func (a *App) cartRow(i int) string {
	k := cartKeyName(i)
	name := a.cartName(k)
	if name == "" {
		name = "empty"
	}
	return fmt.Sprintf("%s: %s.", cartLabel(k), name)
}

func (a *App) optRow(i int) string {
	s := a.optRows[i]
	v := a.cfg.Str(s.Key)
	switch s.Kind {
	case KSecret:
		v = onOff(v != "", "set", "not set")
	case KBool:
		v = onOff(v == "true", "on", "off")
	}
	return fmt.Sprintf("%s: %s. %s", s.Label, v, s.Help)
}

func (a *App) selectedTrack() *Track {
	switch a.view {
	case a.plView:
		if a.view.Cursor < len(a.playlist) {
			return a.playlist[a.view.Cursor].Track
		}
	case a.libView:
		if a.view.Cursor < len(a.results) {
			return a.results[a.view.Cursor]
		}
	}
	return nil
}

// --- playlist editing ---

func (a *App) insertAt(pos int, it *Item) {
	a.playlist = append(a.playlist, nil)
	copy(a.playlist[pos+1:], a.playlist[pos:])
	a.playlist[pos] = it
	if a.next == nil {
		a.next = it
	}
	a.stateDirty = true
}

func (a *App) plKey(k string) bool {
	n := len(a.playlist)
	c := a.plView.Cursor
	switch k {
	case "enter":
		if n > 0 {
			a.play(a.playlist[c])
		}
	case "c":
		a.openTool()
	case "C":
		a.assignCart()
	case "[", "]":
		j := c + 1
		if k == "[" {
			j = c - 1
		}
		if n == 0 || j < 0 || j >= n {
			a.say("Cannot move further.")
			return true
		}
		a.playlist[c], a.playlist[j] = a.playlist[j], a.playlist[c]
		a.plView.Cursor = j
		if a.current != nil {
			if i := a.indexOf(a.current.Item); i >= 0 {
				a.next = nil
				if i+1 < n {
					a.next = a.playlist[i+1]
				}
			}
		}
		a.stateDirty = true
		a.say("Moved. %s", a.plRow(j))
	case "d", "delete":
		a.removeItem()
	case "u":
		a.undoRemove()
	case "i":
		a.ask("Path of file to add, Enter alone cancels:", a.addFile)
	case "O":
		a.ask("Playlist file to open, Enter alone cancels:", func(p string) {
			if p != "" {
				a.loadPlaylist(expandHome(p))
			} else {
				a.say("Cancelled.")
			}
		})
	case "V":
		a.ask("Save playlist as, Enter alone cancels:", a.savePlaylist)
	case "X":
		a.say("Clear the whole playlist? Press y to clear, any other key to keep it.")
		a.pendingKey = func(k string) {
			if k != "y" && k != "Y" {
				a.say("Kept.")
				return
			}
			a.playlist, a.next, a.undo = nil, nil, nil
			a.plView.Cursor = 0
			a.stateDirty = true
			a.say("Playlist cleared.")
		}
	default:
		return false
	}
	return true
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[2:])
	}
	return p
}

func (a *App) removeItem() {
	if len(a.playlist) == 0 {
		a.say("Empty.")
		return
	}
	c := a.plView.Cursor
	it := a.playlist[c]
	a.undo = &undoEntry{item: it, index: c, isNext: a.next == it}
	if a.next == it {
		a.next = a.following(it)
	}
	a.playlist = append(a.playlist[:c], a.playlist[c+1:]...)
	if c >= len(a.playlist) && c > 0 {
		a.plView.Cursor = c - 1
	}
	a.stateDirty = true
	msg := "Removed " + it.Track.Name() + ". u undoes."
	if len(a.playlist) > 0 {
		msg += " " + a.plRow(a.plView.Cursor)
	}
	a.say("%s", msg)
}

func (a *App) undoRemove() {
	u := a.undo
	if u == nil {
		a.say("Nothing to undo.")
		return
	}
	a.undo = nil
	pos := min(u.index, len(a.playlist))
	a.insertAt(pos, u.item)
	if u.isNext {
		a.next = u.item
	}
	a.plView.Cursor = pos
	a.say("Restored. %s", a.plRow(pos))
}

func (a *App) addTrack(t *Track) {
	pos := 0
	if len(a.playlist) > 0 {
		pos = a.plView.Cursor + 1
	}
	a.insertAt(pos, &Item{t})
	if a.current == nil && len(a.playlist) == 1 {
		a.plView.Cursor = 0
	} else if len(a.playlist) > 1 {
		a.plView.Cursor = pos
	}
	a.say("Added %s to the playlist.", t.Name())
}

func (a *App) addFile(p string) {
	if p == "" {
		a.say("Cancelled.")
		return
	}
	p = expandHome(p)
	a.resolveAsync([]string{p}, func(ts []*Track, _ int) {
		if len(ts) == 0 {
			a.alert("Could not read that file.")
			return
		}
		a.addTrack(ts[0])
	})
}

func (a *App) resolveAsync(paths []string, done func([]*Track, int)) {
	go func() {
		ts, missing := a.lib.Resolve(paths)
		a.post <- func() { done(ts, missing) }
	}()
}

// loadPlaylist replaces the upcoming list. The track on the air keeps going.
func (a *App) loadPlaylist(p string) {
	paths, err := ReadM3U(p)
	if err != nil {
		a.alert("Could not open the playlist: %v.", err)
		return
	}
	a.resolveAsync(paths, func(ts []*Track, missing int) {
		a.disarm()
		a.playlist = a.playlist[:0:0]
		for _, t := range ts {
			a.playlist = append(a.playlist, &Item{t})
		}
		a.next = nil
		if len(a.playlist) > 0 {
			a.next = a.playlist[0]
		}
		a.plView.Cursor = 0
		a.undo = nil
		a.stateDirty = true
		a.say("Loaded %d tracks from %s.", len(ts), filepath.Base(p))
		if missing > 0 {
			a.alert("%d tracks in that playlist could not be read.", missing)
		}
		if a.automation && a.current == nil {
			a.startNext()
		}
	})
}

func (a *App) savePlaylist(p string) {
	if p == "" {
		a.say("Cancelled.")
		return
	}
	p = expandHome(p)
	if filepath.Ext(p) == "" {
		p += ".m3u8"
	}
	ts := make([]*Track, len(a.playlist))
	for i, it := range a.playlist {
		ts[i] = it.Track
	}
	if err := WriteM3U(p, ts); err != nil {
		a.alert("Could not save: %v.", err)
		return
	}
	a.say("Saved %d tracks to %s.", len(ts), p)
}

// --- library ---

func (a *App) startScan(announce bool) {
	if a.scanning {
		a.say("Already scanning.")
		return
	}
	a.scanning = true
	if announce {
		a.say("Scanning music folders.")
	}
	dirs := []string{}
	for _, d := range strings.Split(a.cfg.Str("library_dirs"), ";") {
		if d = strings.TrimSpace(d); d != "" {
			dirs = append(dirs, expandHome(d))
		}
	}
	before := a.lib.Count()
	go func() {
		n, failed, absent := a.lib.Scan(dirs)
		a.post <- func() {
			a.scanning = false
			if announce || n != before {
				a.say("Library has %d tracks.", n)
			}
			if failed > 0 {
				a.say("%d files could not be read.", failed)
			}
			for _, d := range absent {
				a.say("Music folder %s is missing or empty, so its tracks were kept as they were. Is the drive connected?", d)
			}
		}
	}()
}

func (a *App) search(q string) {
	if q == "" {
		a.say("Cancelled.")
		return
	}
	a.results = a.lib.Search(q)
	a.libView.Cursor = 0
	if len(a.results) == 0 {
		msg := "No matches."
		if a.lib.Count() == 0 {
			msg = "The library is empty. Press o to set your music folders, then capital R to scan."
		}
		a.say("%s", msg)
		return
	}
	a.open(a.libView)
	a.say("%d results. Down arrow moves into them.", len(a.results))
}

func (a *App) libKey(k string) bool {
	switch k {
	case "enter":
		if t := a.selectedTrack(); t != nil {
			a.addTrack(t)
		}
	case "c":
		a.openTool()
	case "C":
		a.assignCart()
	default:
		return false
	}
	return true
}

// --- carts ---

func (a *App) loadCarts() {
	if b, err := os.ReadFile(filepath.Join(a.dir, "carts.json")); err == nil {
		json.Unmarshal(b, &a.carts)
	}
}

func (a *App) saveCarts() {
	b, _ := json.MarshalIndent(a.carts, "", " ")
	if err := writeAtomic(filepath.Join(a.dir, "carts.json"), b); err != nil {
		a.alert("Could not save carts: %v.", err)
	}
}

func (a *App) pressCart(k string) {
	if v := a.cartVoices[k]; v != nil {
		a.mix.Fade(v, 0.2)
		delete(a.cartVoices, k)
		a.say("Cart %s stopped.", cartLabel(k))
		return
	}
	p := a.carts[k]
	if p == "" {
		a.say("Cart %s is empty.", cartLabel(k))
		return
	}
	if _, err := os.Stat(p); err != nil {
		a.alert("Cart %s file is missing.", cartLabel(k))
		return
	}
	v, err := NewFileVoice(p, a.lib.Marks(p).Start, BusAir, k)
	if err != nil {
		a.alert("Cart failed: %v.", err)
		return
	}
	a.mix.Add(v)
	a.cartVoices[k] = v
	a.everPlayed = true
	a.say("Cart %s: %s.", cartLabel(k), a.cartName(k))
}

func (a *App) assignCart() {
	t := a.selectedTrack()
	if t == nil {
		a.say("Nothing selected.")
		return
	}
	a.say("Press the function key for %s, or Escape to cancel.", t.Name())
	a.pendingKey = func(k string) {
		if _, ok := cartIndex(k); !ok || len(k) < 2 {
			a.say("Cancelled.")
			return
		}
		a.carts[k] = t.Path
		a.saveCarts()
		a.say("%s assigned to cart %s.", t.Name(), cartLabel(k))
	}
}

func (a *App) cartKey(k string) bool {
	key := cartKeyName(a.cartView.Cursor)
	switch k {
	case "enter":
		a.pressCart(key)
	case "d", "delete":
		delete(a.carts, key)
		a.saveCarts()
		a.say("Cart %s cleared.", cartLabel(key))
	default:
		return false
	}
	return true
}

// --- track tool ---

func (a *App) closeTool() {
	if a.tool == nil {
		return
	}
	if a.tool.Voice != nil {
		a.mix.Remove(a.tool.Voice)
	}
	a.tool = nil
}

func (a *App) openTool() {
	t := a.selectedTrack()
	if t == nil {
		a.say("Nothing selected.")
		return
	}
	a.closeTool()
	a.tool = &Tool{Track: t}
	a.toolPlay(0)
	a.say("Track tool, heard only on the cue output: %s, %s. %s Press h for help, Escape to leave.", t.Name(), fmtDur(t.Duration), a.toolMarks())
}

func (a *App) toolPlay(pos float64) {
	tl := a.tool
	if tl.Voice != nil {
		a.mix.Remove(tl.Voice)
		tl.Voice = nil
	}
	pos = max(0, min(pos, max(0, tl.Track.Duration-0.1)))
	tl.Pos = pos
	v, err := NewFileVoice(tl.Track.Path, pos, BusCue, nil)
	if err != nil {
		a.alert("Cannot preview: %v.", err)
		return
	}
	v.paused.Store(tl.Paused)
	a.mix.Add(v)
	tl.Voice = v
}

func (a *App) toolPos() float64 {
	if a.tool.Voice != nil {
		return a.tool.Voice.Position()
	}
	return a.tool.Pos
}

func (a *App) toolMarks() string {
	m := a.lib.Marks(a.tool.Track.Path)
	if m == (Marks{}) {
		return "No marks."
	}
	var p []string
	if m.Start > 0 {
		p = append(p, "Start "+fmtDur(m.Start))
	}
	if m.Intro > 0 {
		p = append(p, "Intro "+fmtDur(m.Intro))
	}
	if m.Segue > 0 {
		p = append(p, "Segue "+fmtDur(m.Segue))
	}
	return strings.Join(p, ", ") + "."
}

func (a *App) toolKey(k string) bool {
	tl := a.tool
	seek := func(d float64) {
		a.toolPlay(a.toolPos() + d)
		a.say("%s.", fmtDur(tl.Pos))
	}
	mark := func(label string, set func(*Marks, float64)) {
		m := a.lib.Marks(tl.Track.Path)
		p := a.toolPos()
		set(&m, p)
		if err := a.lib.SetMarks(tl.Track.Path, m); err != nil {
			a.alert("Could not save the mark: %v.", err)
			return
		}
		a.say("%s mark set at %s.", label, fmtDur(p))
	}
	switch k {
	case "esc":
		a.closeTool()
		a.say("Left the track tool.")
	case "left":
		seek(-5)
	case "right":
		seek(5)
	case "pageup":
		seek(-30)
	case "pagedown":
		seek(30)
	case "home":
		a.toolPlay(0)
		a.say("Start of track.")
	case "end":
		a.toolPlay(tl.Track.Duration - 10)
		a.say("Last 10 seconds.")
	case " ":
		tl.Paused = !tl.Paused
		if tl.Voice != nil {
			tl.Voice.paused.Store(tl.Paused)
		} else if !tl.Paused {
			a.toolPlay(tl.Pos)
		}
		a.say("%s at %s.", onOff(tl.Paused, "Paused", "Playing"), fmtDur(a.toolPos()))
	case "t":
		a.say("At %s of %s. %s", fmtDur(a.toolPos()), fmtDur(tl.Track.Duration), a.toolMarks())
	case "B":
		mark("Start", func(m *Marks, p float64) { m.Start = p })
	case "I":
		mark("Intro", func(m *Marks, p float64) { m.Intro = p })
	case "E":
		mark("Segue", func(m *Marks, p float64) { m.Segue = p })
	case "x":
		if err := a.lib.SetMarks(tl.Track.Path, Marks{}); err != nil {
			a.alert("Could not clear the marks: %v.", err)
			return true
		}
		a.say("All marks cleared for this track.")
	default:
		return false
	}
	return true
}

// --- options ---

func (a *App) optKey(k string) bool {
	if k != "enter" {
		return false
	}
	s := a.optRows[a.optView.Cursor]
	switch s.Kind {
	case KBool:
		a.setOption(s, onOff(!a.cfg.Bool(s.Key), "true", "false"))
	case KChoice:
		c := settingChoices[s.Key]
		i := slices.Index(c, a.cfg.Str(s.Key))
		a.setOption(s, c[(i+1)%len(c)])
	case KSink, KSource:
		a.chooseDevice(s)
	case KNumber:
		a.ask(s.Label+", currently "+a.cfg.Str(s.Key)+", Enter alone keeps it:", func(v string) {
			if v == "" {
				a.say("Unchanged.")
				return
			}
			if _, err := strconv.ParseFloat(v, 64); err != nil {
				a.alert("That is not a number. Unchanged.")
				return
			}
			a.setOption(s, v)
		})
	default:
		set := func(v string) {
			if v == "" {
				a.say("Unchanged.")
				return
			}
			a.setOption(s, v)
		}
		if s.Kind == KSecret {
			a.askSecret(s.Label+", not shown as you type, Enter alone keeps it:", set)
		} else {
			a.ask(s.Label+", currently "+a.cfg.Str(s.Key)+", Enter alone keeps it:", set)
		}
	}
	return true
}

func (a *App) setOption(s Setting, v string) {
	a.cfg.Set(s.Key, v)
	if err := a.cfg.Save(); err != nil {
		a.alert("Could not save settings: %v.", err)
	}
	a.applyAudioOptions()
	switch s.Key {
	case "air_device":
		if err := a.mix.OpenAir(v); err != nil {
			a.alert("%v", err)
		}
	case "cue_device":
		if err := a.mix.OpenCue(v); err != nil {
			a.alert("%v", err)
		}
	case "library_dirs":
		a.say("Saved. Press capital R to scan the new folders.")
	}
	a.say("%s", a.optRow(a.optView.Cursor))
}

type deviceInfo struct{ Name, Description string }

func listDevices(kind string) []deviceInfo {
	out, err := exec.Command("pactl", "-f", "json", "list", kind).Output()
	if err != nil {
		return nil
	}
	var list []deviceInfo
	json.Unmarshal(out, &list)
	if kind == "sources" {
		kept := list[:0]
		for _, d := range list {
			if !strings.HasSuffix(d.Name, ".monitor") {
				kept = append(kept, d)
			}
		}
		list = kept
	}
	return list
}

func (a *App) chooseDevice(s Setting) {
	kind := "sinks"
	if s.Kind == KSource {
		kind = "sources"
	}
	devs := []deviceInfo{{"default", "System default"}, {"none", "None, turned off"}}
	for _, d := range listDevices(kind) {
		// Station's private TeamTalk devices must not be used for anything else.
		if !strings.Contains(d.Name, ttInSink) && !strings.Contains(d.Name, ttOutSink) {
			devs = append(devs, d)
		}
	}
	back := a.view
	v := &View{Name: "Choose " + s.Label + ", Enter selects, Escape cancels", Len: func() int { return len(devs) },
		Row: func(i int) string { return fmt.Sprintf("%s. %d of %d.", devs[i].Description, i+1, len(devs)) }}
	v.Key = func(k string) bool {
		switch k {
		case "enter":
			a.view = back
			a.headerFocus = false
			a.setOption(s, devs[v.Cursor].Name)
		case "esc":
			a.view = back
			a.say("Unchanged.")
		case "tab", "shifttab":
		default:
			return false
		}
		return true
	}
	a.open(v)
}

// --- TeamTalk ---

func (a *App) applyTT() {
	a.mix.SetTT(TTSettings{OnAir: a.cfg.Bool("tt_on_air"), Send: a.cfg.Bool("tt_send"),
		Duck: a.cfg.Bool("tt_duck"), Monitor: a.cfg.Bool("tt_monitor"),
		Recv: float32(a.cfg.Num("tt_recv_level") / 100), SendLevel: float32(a.cfg.Num("tt_send_level") / 100)})
}

func (a *App) saveCfg() {
	if err := a.cfg.Save(); err != nil {
		a.alert("Could not save settings: %v.", err)
	}
}

func (a *App) toggleTTLink() { a.setTTLink(!a.ttLinked) }

func (a *App) setTTLink(on bool) {
	if a.ttBusy {
		a.say("The TeamTalk link is still changing. One moment.")
		return
	}
	if on == a.ttLinked {
		return
	}
	a.ttBusy = true
	a.cfg.Set("tt_link", onOff(on, "true", "false"))
	a.saveCfg()
	if !on {
		a.ttLinked = false
		a.ttStatus = TTStatus{}
		a.mix.CloseTT()
		go func() {
			ttDestroy()
			a.post <- func() {
				a.ttBusy = false
				a.say("TeamTalk link off. TeamTalk is back on your normal sound devices.")
			}
		}()
		return
	}
	go func() {
		err := ttCreate()
		a.post <- func() {
			a.ttBusy = false
			if err == nil {
				err = a.mix.OpenTT()
			}
			if err != nil {
				a.alert("TeamTalk link failed: %v.", err)
				a.cfg.Set("tt_link", "false")
				a.saveCfg()
				return
			}
			a.ttLinked = true
			a.say("TeamTalk link on. Looking for TeamTalk.")
			a.runRoute()
		}
	}()
}

func (a *App) runRoute() {
	a.ttRouting = true
	go func() {
		st := ttRoute()
		a.post <- func() {
			a.ttRouting = false
			if !a.ttLinked {
				return
			}
			was := a.ttStatus
			a.ttStatus = st
			switch {
			case st.Err != "" && st.Err != was.Err:
				a.alert("TeamTalk routing problem: %s.", st.Err)
			case st.Speaker && st.Mic && !(was.Speaker && was.Mic):
				a.say("TeamTalk connected through Station.")
			case was.Speaker && !st.Speaker && !st.Mic:
				a.alert("TeamTalk has gone away.")
			}
		}
	}()
}

func (a *App) ttStatusText() string {
	switch {
	case !a.ttLinked:
		return "not linked"
	case a.ttStatus.Speaker && a.ttStatus.Mic:
		return "connected, callers and send both routed"
	case a.ttStatus.Speaker:
		return "callers routed, but TeamTalk has no microphone open"
	case a.ttStatus.Mic:
		return "send routed, but TeamTalk has no speaker open"
	}
	return "waiting for TeamTalk to open its sound devices"
}

func (a *App) ttRow(i int) string {
	on := func(k string) string { return onOff(a.cfg.Bool(k), "on", "off") }
	level := func(k string) string {
		return strconv.Itoa(int(a.cfg.Num(k))) + " percent. Left and right arrows change it."
	}
	switch i {
	case 0:
		return "TeamTalk link: " + onOff(a.ttLinked, "on", "off") + ". Enter or capital T changes it."
	case 1:
		return "Status: " + a.ttStatusText() + "."
	case 2:
		return "Callers on the air: " + on("tt_on_air") + "."
	case 3:
		return "Send to TeamTalk: " + on("tt_send") + ". Music, carts and your microphone, never the callers themselves."
	case 4:
		return "Caller level: " + level("tt_recv_level")
	case 5:
		return "Send level: " + level("tt_send_level")
	case 6:
		return "Music dips for callers: " + on("tt_duck") + "."
	}
	return "Hear callers on air output: " + on("tt_monitor") + "."
}

func (a *App) ttKey(k string) bool {
	row := a.ttView.Cursor
	toggle := map[int]string{2: "tt_on_air", 3: "tt_send", 6: "tt_duck", 7: "tt_monitor"}
	levels := map[int]string{4: "tt_recv_level", 5: "tt_send_level"}
	switch k {
	case "enter":
		if row == 0 {
			a.toggleTTLink()
			return true
		}
		key, ok := toggle[row]
		if !ok {
			return true
		}
		a.cfg.Set(key, onOff(!a.cfg.Bool(key), "true", "false"))
	case "left", "right":
		key, ok := levels[row]
		if !ok {
			return true
		}
		v := a.cfg.Num(key) + map[string]float64{"left": -5, "right": 5}[k]
		a.cfg.Set(key, strconv.Itoa(int(min(200, max(0, v)))))
	default:
		return false
	}
	a.saveCfg()
	a.applyTT()
	a.say("%s", strings.SplitN(a.ttRow(row), ".", 2)[0]+".")
	return true
}

// --- streaming and recording ---

// streamURL is where the stream is sent. withLogin puts the username and
// password in it, which is only used when they cannot go in the private file.
func (a *App) streamURL(withLogin bool) string {
	u := url.URL{Scheme: a.streamScheme(),
		Host: a.cfg.Str("stream_host") + ":" + a.cfg.Str("stream_port"), Path: a.cfg.Str("stream_mount")}
	if withLogin {
		u.User = url.UserPassword(a.cfg.Str("stream_user"), a.cfg.Str("stream_password"))
	}
	return u.String()
}

func pcmInputArgs() []string {
	return []string{"-nostdin", "-v", "error", "-f", "s16le", "-ar", strconv.Itoa(Rate), "-ac", strconv.Itoa(Channels), "-i", "pipe:0", "-vn"}
}

// --- saved state ---

type savedState struct {
	Paths  []string
	Next   int
	Cursor int
}

func (a *App) saveState() {
	s := savedState{Next: -1, Cursor: a.plView.Cursor}
	for i, it := range a.playlist {
		s.Paths = append(s.Paths, it.Track.Path)
		if it == a.next {
			s.Next = i
		}
	}
	b, _ := json.Marshal(s)
	err := writeAtomic(filepath.Join(a.dir, "state.json"), b)
	if err != nil && !a.saveFailed {
		a.alert("The playlist could not be saved: %v. Is the disk full?", err)
	}
	a.saveFailed = err != nil
	a.stateDirty = false
	a.stateSaved = time.Now()
}

// restoredItems rebuilds the playlist from saved paths. A track that cannot
// be read just now (its drive is not connected yet, say) keeps its place,
// known only by its file, so that saving again does not forget it.
func restoredItems(paths []string, tracks []*Track, next int) (items []*Item, nextItem *Item, missing int) {
	for i, p := range paths {
		t := tracks[i]
		if t == nil {
			t = &Track{Path: p}
			missing++
		}
		it := &Item{t}
		items = append(items, it)
		if i == next {
			nextItem = it
		}
	}
	return items, nextItem, missing
}

func (a *App) restoreState() {
	b, err := os.ReadFile(filepath.Join(a.dir, "state.json"))
	if err != nil {
		return
	}
	var s savedState
	if json.Unmarshal(b, &s) != nil || len(s.Paths) == 0 {
		return
	}
	go func() {
		tracks := a.lib.ResolveEach(s.Paths)
		a.post <- func() {
			items, next, missing := restoredItems(s.Paths, tracks, s.Next)
			a.playlist = append(a.playlist, items...)
			if a.next == nil {
				a.next = next
			}
			a.plView.Cursor = min(s.Cursor, max(0, len(a.playlist)-1))
			msg := fmt.Sprintf("Restored %d tracks from last time.", len(items))
			if a.next != nil {
				msg += " Next: " + a.next.Track.Name() + "."
			}
			a.say("%s", msg)
			if missing > 0 {
				a.say("%d of them cannot be found right now. They keep their place in the playlist. Is the music drive connected?", missing)
			}
		}
	}()
}

var helpLines = []string{
	"Tab and Shift Tab move between the tabs: Playlist, Library, Carts, TeamTalk, Recording, Options, History and Help.",
	"Up and down arrows move through any list. Home, End, Page Up and Page Down also work. Escape returns to the playlist.",
	"Capital T: TeamTalk link on or off. The TeamTalk tab has its levels and switches.",
	"Space: start the next track.",
	"Enter, in the playlist: play the selected track now.",
	"s: stop with a fade. Capital S: stop instantly. Either one also turns automation off.",
	"a: automation on or off. When on, tracks follow each other by themselves.",
	"m: microphone open or closed. Music dips while it is open.",
	"F1 to F12, and Shift with F1 to F12: play or stop a cart.",
	"t: time left in this track. n: what is next. w: full status. k: the time and date.",
	"b: backtime. Tells you how the playlist lands on the top of the hour.",
	"f: search the library. Enter on a result adds it after the selected playlist track.",
	"g: list of carts. Enter plays one, d clears one.",
	"p: playlist tab. l: history tab. o: options tab, including sound devices and stream settings.",
	"e: stream to Icecast or AzuraCast on or off. r: record the programme on or off. The Recording tab chooses formats.",
	"Capital R: rescan the music folders.",
	"In the playlist, left and right brackets move the selected track up or down.",
	"In the playlist, d or Delete removes the selected track, and u brings it back.",
	"In the playlist, i adds a file by path. Capital O opens a playlist. Capital V saves it. Capital X clears it.",
	"Capital C, on a playlist or library track: assign it to a cart.",
	"c, on a playlist or library track: open the track tool, for private preview on the cue output.",
	"In the track tool, left and right arrows seek 5 seconds, Page Up and Page Down 30. Space pauses. t tells the position.",
	"In the track tool, capital B marks where the track starts, capital I the end of the intro, and capital E where the next track should come in.",
	"In the track tool, x clears the marks, and Escape leaves.",
	"Capital Q: quit.",
	"A daily play log and a schedule.txt file for timed events live in the Station settings folder.",
}
