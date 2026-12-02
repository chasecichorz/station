package main

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// TeamTalk is linked through two private PipeWire devices.
//
//	TeamTalk speaker -> ttInSink -> Station -> listeners and you
//	Station send mix -> ttOutSink -> TeamTalk microphone
//
// The send mix never contains ttInSink, so callers cannot hear themselves
// come back.
const (
	ttInSink    = "station_teamtalk_in"
	ttOutSink   = "station_to_teamtalk"
	ttInSource  = ttInSink + ".monitor"
	ttOutSource = ttOutSink + ".monitor"
)

func shortNames(kind string) (map[string]string, error) {
	out, err := exec.Command("pactl", "list", "short", kind).Output()
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Split(l, "\t")
		if len(f) >= 2 {
			m[f[1]] = f[0]
		}
	}
	return m, nil
}

// ttCreate makes the two devices, reusing any left by a crash.
func ttCreate() error {
	have, err := shortNames("sinks")
	if err != nil {
		return fmt.Errorf("cannot talk to PipeWire: %w", err)
	}
	for _, d := range []struct{ name, desc string }{
		{ttInSink, "Station-from-TeamTalk"}, {ttOutSink, "Station-to-TeamTalk"}} {
		if _, ok := have[d.name]; ok {
			continue
		}
		out, err := exec.Command("pactl", "load-module", "module-null-sink", "sink_name="+d.name,
			"rate=48000", "channels=2", "channel_map=front-left,front-right",
			"sink_properties=device.description="+d.desc).CombinedOutput()
		if err != nil {
			return fmt.Errorf("could not create %s: %s", d.desc, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// ttDestroy removes the devices. TeamTalk then returns to the normal ones.
func ttDestroy() {
	out, err := exec.Command("pactl", "list", "short", "modules").Output()
	if err != nil {
		return
	}
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Split(l, "\t")
		if len(f) >= 3 && f[1] == "module-null-sink" &&
			(strings.Contains(f[2], "sink_name="+ttInSink) || strings.Contains(f[2], "sink_name="+ttOutSink)) {
			exec.Command("pactl", "unload-module", f[0]).Run()
		}
	}
}

// TTStatus says what the router found.
type TTStatus struct {
	Speaker bool
	Mic     bool
	Err     string
}

type ttStream struct {
	Index      int
	Sink       int
	Source     int
	Properties map[string]any
}

func (s ttStream) isTeamTalk() bool {
	if v, _ := s.Properties["application.name"].(string); strings.HasPrefix(v, "Station ") {
		return false // Never reroute our own streams.
	}
	for _, k := range []string{"application.name", "application.process.binary"} {
		if v, ok := s.Properties[k].(string); ok && strings.Contains(strings.ToLower(v), "teamtalk") {
			return true
		}
	}
	return false
}

func listStreams(kind string) ([]ttStream, error) {
	out, err := exec.Command("pactl", "-f", "json", "list", kind).Output()
	if err != nil {
		return nil, err
	}
	var l []ttStream
	return l, json.Unmarshal(out, &l)
}

// ttRoute moves TeamTalk's streams onto the private devices wherever they are.
func ttRoute() TTStatus {
	var st TTStatus
	sinks, err1 := shortNames("sinks")
	sources, err2 := shortNames("sources")
	inputs, err3 := listStreams("sink-inputs")
	outputs, err4 := listStreams("source-outputs")
	for _, e := range []error{err1, err2, err3, err4} {
		if e != nil {
			st.Err = e.Error()
			return st
		}
	}
	want := fmt.Sprint(sinks[ttInSink])
	for _, s := range inputs {
		if !s.isTeamTalk() {
			continue
		}
		st.Speaker = true
		if fmt.Sprint(s.Sink) != want {
			if out, err := exec.Command("pactl", "move-sink-input", fmt.Sprint(s.Index), ttInSink).CombinedOutput(); err != nil {
				st.Speaker = false
				st.Err = strings.TrimSpace(string(out))
			}
		}
	}
	want = fmt.Sprint(sources[ttOutSource])
	for _, s := range outputs {
		if !s.isTeamTalk() {
			continue
		}
		st.Mic = true
		if fmt.Sprint(s.Source) != want {
			if out, err := exec.Command("pactl", "move-source-output", fmt.Sprint(s.Index), ttOutSource).CombinedOutput(); err != nil {
				st.Mic = false
				st.Err = strings.TrimSpace(string(out))
			}
		}
	}
	return st
}
