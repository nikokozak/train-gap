package tui

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/nikokozak/train-gap/internal/lines"
	"github.com/nikokozak/train-gap/internal/proxy"
	"github.com/nikokozak/train-gap/internal/sim"
	"github.com/nikokozak/train-gap/rides"
)

func TestSignalBars(t *testing.T) {
	tests := []struct {
		condition sim.Condition
		want      int
	}{
		{sim.Condition{IsConnected: false}, 0},
		{sim.Condition{IsConnected: true, Latency: 500 * time.Millisecond}, 1},
		{sim.Condition{IsConnected: true, Latency: 200 * time.Millisecond}, 2},
		{sim.Condition{IsConnected: true, Latency: 100 * time.Millisecond}, 3},
		{sim.Condition{IsConnected: true, Latency: 40 * time.Millisecond}, 4},
	}
	for _, test := range tests {
		if got := signalBars(test.condition); got != test.want {
			t.Errorf("signalBars(%+v) = %d; want %d", test.condition, got, test.want)
		}
	}
}

// The view must stay inside the terminal at every size, from a wide window to a small pane,
// with the ride list closed and open.
func TestViewFitsTheTerminal(t *testing.T) {
	proxyServer := startTestProxy(t)
	choices := rides.All()
	sizes := []struct{ width, height int }{{120, 30}, {80, 24}, {60, 20}, {40, 12}, {80, 9}, {24, 10}, {20, 8}, {10, 3}}
	for current, chosen := range choices {
		ride := testRide(t, chosen)
		for _, size := range sizes {
			for _, isChoosing := range []bool{false, true} {
				model := NewModel(ride, proxyServer, choices, current)
				model.isChoosing = isChoosing
				updated, _ := model.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
				rows := strings.Split(updated.View(), "\n")
				if len(rows) > size.height {
					t.Errorf("ride %s at %dx%d (list open %v): %d rows", chosen.Name, size.width, size.height, isChoosing, len(rows))
				}
				for _, row := range rows {
					if lipgloss.Width(row) > size.width {
						t.Errorf("ride %s at %dx%d (list open %v): row %q is %d wide", chosen.Name, size.width, size.height, isChoosing, row, lipgloss.Width(row))
					}
				}
			}
		}
	}
}

// A route too long for the row loses the source first, then gets cut; the length stays.
func TestRideListKeepsTheLength(t *testing.T) {
	longest := rides.All()[0]
	for _, ride := range rides.All() {
		if len(ride.Route(lines.Get(ride.LineID))) > len(longest.Route(lines.Get(longest.LineID))) {
			longest = ride
		}
	}
	model := NewModel(testRide(t, longest), startTestProxy(t), []rides.Ride{longest}, 0)
	minutes := fmt.Sprintf("%d min", int(longest.Duration().Round(time.Minute).Minutes()))
	for _, width := range []int{72, 40} {
		row := model.viewRideList(width, 2)[1]
		if !strings.HasSuffix(strings.TrimRight(stripStyles(row), " "), minutes) {
			t.Errorf("width %d: row %q; want it to end with %q", width, stripStyles(row), minutes)
		}
	}
}

// stripStyles removes the terminal color codes from a rendered row.
func stripStyles(row string) string {
	return regexp.MustCompile("\x1b\\[[0-9;]*m").ReplaceAllString(row, "")
}

// tab, down, enter switches to the next ride in the list.
func TestRideListSwitchesTheRide(t *testing.T) {
	choices := rides.All()
	if len(choices) < 2 {
		t.Skip("needs two shipped rides")
	}
	ride := testRide(t, choices[0])
	var model tea.Model = NewModel(ride, startTestProxy(t), choices, 0)
	for _, key := range []tea.KeyMsg{{Type: tea.KeyTab}, {Type: tea.KeyDown}, {Type: tea.KeyEnter}} {
		model, _ = model.Update(key)
	}
	if got := model.(Model); got.current != 1 || got.isChoosing {
		t.Fatalf("after tab, down, enter: current %d, list open %v; want 1, closed", got.current, got.isChoosing)
	}
	if phase, _, _ := ride.Position(); ride.Line().Stations[phase.FromIndex].ID != choices[1].FirstStationID() {
		t.Fatalf("the ride did not switch: at %s; want the start of %s", ride.Line().Stations[phase.FromIndex].ID, choices[1].Name)
	}
}

func startTestProxy(t *testing.T) *proxy.Server {
	t.Helper()
	proxyServer := proxy.NewServer(proxy.LocalHost, 0, func() sim.Condition { return sim.Condition{IsConnected: true} })
	if err := proxyServer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxyServer.Stop() })
	return proxyServer
}

func testRide(t *testing.T, chosen rides.Ride) *sim.Ride {
	t.Helper()
	line := lines.Get(chosen.LineID)
	timeline, err := rides.RoundTrip(chosen, line)
	if err != nil {
		t.Fatal(err)
	}
	return sim.NewRide(line, timeline)
}

func TestEffectText(t *testing.T) {
	tests := []struct {
		condition sim.Condition
		want      string
	}{
		{sim.Condition{IsConnected: false}, "connections wait"},
		{sim.Condition{IsConnected: true, Latency: 38 * time.Millisecond}, "+38 ms each way"},
		{sim.Condition{IsConnected: true, Latency: 600 * time.Millisecond, DownloadBytesPerSecond: 50_000}, "+600 ms each way · 400 kbit/s down"},
		{sim.Condition{IsConnected: true, Latency: 40 * time.Millisecond, DownloadBytesPerSecond: 150_000}, "+40 ms each way · 1.2 Mbit/s down"},
	}
	for _, test := range tests {
		if got := effectText(test.condition); got != test.want {
			t.Errorf("effectText(%+v) = %q; want %q", test.condition, got, test.want)
		}
	}
}

func TestConnectionStates(t *testing.T) {
	waitingOpen := proxy.Connection{IsConnected: true, IsWaiting: true, Stalled: 3 * time.Second}
	open := proxy.Connection{IsConnected: true}
	opening := proxy.Connection{Stalled: 120 * time.Second} // Waited, now dialing.
	closed := proxy.Connection{IsConnected: true, IsClosed: true}

	openCount, waitingCount := countConnections([]proxy.Connection{waitingOpen, open, opening, closed})
	if openCount != 1 || waitingCount != 1 {
		t.Errorf("counts: %d open, %d waiting; want 1 and 1 (each connection counts once)", openCount, waitingCount)
	}

	const width = 72
	for want, connection := range map[string]proxy.Connection{"waiting 3s": waitingOpen, "open": open, "opening · stalled 120s": opening, "closed": closed} {
		connection.Destination = "a-long-host-name.example.com:443"
		row := logRow(connection, width)
		if !strings.Contains(stripStyles(row), want) {
			t.Errorf("row %q does not say %q", row, want)
		}
		if lipgloss.Width(row) != width {
			t.Errorf("row %q is %d wide, want %d", row, lipgloss.Width(row), width)
		}
	}
}
