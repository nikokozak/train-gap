package main

import (
	"flag"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nikokozak/train-gap/internal/proxy"
	"github.com/nikokozak/train-gap/internal/sim"
	"github.com/nikokozak/train-gap/rides"
)

// run passes the command's exit code through and gives the command the proxy environment.
func TestRunCommand(t *testing.T) {
	tests := []struct {
		name     string
		command  []string
		wantCode int
	}{
		{"exit code passes through", []string{"sh", "-c", "exit 3"}, 3},
		{"the proxy environment is set", []string{"sh", "-c", `case "$ALL_PROXY $https_proxy $NODE_USE_ENV_PROXY" in "http://127.0.0.1:"*" http://127.0.0.1:"*" 1") exit 0;; *) exit 1;; esac`}, 0},
		{"a missing command", []string{"/nonexistent/command"}, 127},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			arguments := append([]string{"--speed", "10", "--"}, test.command...)
			if got := runCommand(arguments); got != test.wantCode {
				t.Fatalf("runCommand(%v) = %d; want %d", arguments, got, test.wantCode)
			}
		})
	}
}

// chooseRide picks by name, or at random on a line, and says when a line has no rides.
func TestChooseRide(t *testing.T) {
	options := func(lineID, rideName string) rideOptions {
		return rideOptions{lineID: &lineID, rideName: &rideName}
	}
	shipped := rides.All()[0]

	if ride, err := options("", shipped.Name).chooseRide(); err != nil || ride.Name != shipped.Name {
		t.Fatalf("by name: %s, %v; want %s", ride.Name, err, shipped.Name)
	}
	if ride, err := options(shipped.LineID, "").chooseRide(); err != nil || ride.LineID != shipped.LineID {
		t.Fatalf("on the %s: %+v, %v", shipped.LineID, ride, err)
	}
	if _, err := options("", "no-such-ride").chooseRide(); err == nil {
		t.Fatal("an unknown ride name gave no error")
	}
	if _, err := options("no-such-line", "").chooseRide(); err == nil {
		t.Fatal("a line without rides gave no error")
	}
}

// --udp takes PORT=HOST:PORT.
func TestParseUDPRelay(t *testing.T) {
	tests := []struct {
		value   string
		want    udpRelay
		wantErr bool
	}{
		{"8053=1.1.1.1:53", udpRelay{8053, "1.1.1.1:53"}, false},
		{"4433=example.com:443", udpRelay{4433, "example.com:443"}, false},
		{"4433=[2606:4700::1111]:53", udpRelay{4433, "[2606:4700::1111]:53"}, false},
		{"1.1.1.1:53", udpRelay{}, true},     // No local port.
		{"8053=1.1.1.1", udpRelay{}, true},   // No destination port.
		{"0=1.1.1.1:53", udpRelay{}, true},   // Port 0 would hide where to send.
		{"dns=1.1.1.1:53", udpRelay{}, true}, // Not a number.
	}
	for _, test := range tests {
		got, err := parseUDPRelay(test.value)
		if (err != nil) != test.wantErr || got != test.want {
			t.Errorf("parseUDPRelay(%q) = %+v, %v; want %+v, error %v", test.value, got, err, test.want, test.wantErr)
		}
	}
}

// The help names each flag's argument. Go's flag package takes the first back-quoted word in the
// description as that name.
func TestFlagHelpNamesTheArguments(t *testing.T) {
	flags := flag.NewFlagSet("train-gap", flag.ContinueOnError)
	addRideFlags(flags, 1080)
	var help strings.Builder
	flags.SetOutput(&help)
	flags.PrintDefaults()
	for _, want := range []string{"-ride name", "-udp PORT=HOST:PORT"} {
		if !strings.Contains(help.String(), want) {
			t.Errorf("the help has no %q:\n%s", want, help.String())
		}
	}
}

// --demo's requests go through the proxy, one connection each, and download the whole response.
func TestDemoTrafficGoesThroughTheProxy(t *testing.T) {
	proxyServer := proxy.NewServer(proxy.LocalHost, 0, func() sim.Condition { return sim.Condition{IsConnected: true} })
	if err := proxyServer.Start(); err != nil {
		t.Fatal(err)
	}
	defer proxyServer.Stop()
	// The demo keeps sending requests until the test binary exits; with the proxy stopped, they fail.
	startDemoTraffic(proxyServer.Port())

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, connection := range proxyServer.RecentConnections() {
			if connection.IsClosed && connection.BytesReceived >= demoBodySize {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no finished demo request in the log: %+v", proxyServer.RecentConnections())
}

// A command that a signal ends gives 128 + the signal, as in a shell. ExitCode alone gives -1.
func TestRunReportsASignalAsAShellDoes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh and Unix signals")
	}
	if code := runCommand([]string{"--", "sh", "-c", "kill -TERM $$"}); code != 143 {
		t.Fatalf("exit code %d; want 143 (128 + SIGTERM)", code)
	}
}
