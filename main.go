package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/nikokozak/train-gap/internal/lines"
	"github.com/nikokozak/train-gap/internal/proxy"
	"github.com/nikokozak/train-gap/internal/recording"
	"github.com/nikokozak/train-gap/internal/sim"
	"github.com/nikokozak/train-gap/internal/tui"
	"github.com/nikokozak/train-gap/rides"
)

const usage = `Train-Gap: ride the NYC subway from your terminal

A proxy (SOCKS5 and HTTP on one port) that replays real subway rides: the cell service and
delay measured in every second, there and back. Route your traffic through it to see how your
app handles tunnels without service, stalls, and slow recovery.

Usage:
  train-gap [flags]                    Show the ride in the terminal and run the proxy.
  train-gap run [flags] -- <command>   Run a command through the proxy while the ride plays.
  train-gap rides                      List the recorded rides.
  train-gap --version                  Print the version.

Without --ride, Train-Gap picks a random ride (on --line, if given). UDP does not go through
the proxy; --udp relays one UDP destination through the ride.

Flags:
`

const examples = `
Examples:
  train-gap                                 # a random ride; proxy on port 1080
  train-gap --line 3 --speed 4              # a random 3-train ride, four times real time
  train-gap run --speed 4 -- npm test       # run your tests on a ride
  train-gap --ride session.ndjson           # your own recording from the iPhone recorder
  train-gap --demo                          # send sample requests through the ride
  train-gap --lan                           # a phone on the same Wi-Fi can use the proxy
  curl --proxy http://localhost:1080 https://example.com
  train-gap --udp 8053=1.1.1.1:53           # then: dig @127.0.0.1 -p 8053 example.com
`

// releaseVersion is set for release builds: -ldflags "-X main.releaseVersion=v0.1.0". The release
// workflow and the Homebrew formula set it, because they build without git history.
var releaseVersion string

// versionText is the release version, or else the one that the Go build records: the module
// version for go install, a version from git for go build in a checkout, "(devel)" for go run.
func versionText() string {
	if releaseVersion != "" {
		return releaseVersion
	}
	if info, isAvailable := debug.ReadBuildInfo(); isAvailable {
		return info.Main.Version
	}
	return "(unknown)"
}

// rideOptions are the flags shared by both modes.
type rideOptions struct {
	lineID    *string
	rideName  *string
	port      *int
	speed     *float64
	isPaused  *bool
	isOnLAN   *bool
	udpRelays *[]udpRelay
}

// udpRelay is one --udp flag: datagrams to port (on 127.0.0.1, or with --lan, every interface) go to destination.
type udpRelay struct {
	port        int
	destination string // host:port
}

func addRideFlags(flags *flag.FlagSet, defaultPort int) rideOptions {
	options := rideOptions{
		lineID:    flags.String("line", "", "ride a random recording on this line"),
		rideName:  flags.String("ride", "", "the `name` of a ride from 'train-gap rides', a ride file (.json), or an iPhone recording (.ndjson)"),
		port:      flags.Int("port", defaultPort, "proxy port, SOCKS5 and HTTP (0 picks a free port)"),
		speed:     flags.Float64("speed", 1.0, "simulation speed, 0.1 to 10 (1 is real time)"),
		isPaused:  flags.Bool("manual", false, "start paused; press n to step through stops and runs"),
		isOnLAN:   flags.Bool("lan", false, "also accept phones and other devices on this computer's Wi-Fi or Ethernet network; they can reach what it can, except its localhost"),
		udpRelays: &[]udpRelay{},
	}
	flags.Func("udp", "relay UDP from 127.0.0.1:PORT to HOST:PORT through the ride, given as `PORT=HOST:PORT` (repeatable)", func(value string) error {
		relay, err := parseUDPRelay(value)
		if err != nil {
			return err
		}
		*options.udpRelays = append(*options.udpRelays, relay)
		return nil
	})
	return options
}

// parseUDPRelay reads "8053=1.1.1.1:53".
func parseUDPRelay(value string) (udpRelay, error) {
	portText, destination, hasEquals := strings.Cut(value, "=")
	port, err := strconv.Atoi(portText)
	if !hasEquals || err != nil || port < 1 || port > 65535 {
		return udpRelay{}, fmt.Errorf("want PORT=HOST:PORT, for example 8053=1.1.1.1:53")
	}
	if _, _, err := net.SplitHostPort(destination); err != nil {
		return udpRelay{}, fmt.Errorf("destination %q: %w", destination, err)
	}
	return udpRelay{port: port, destination: destination}, nil
}

// startProxy starts the proxy and the UDP relays for the ride.
func (options rideOptions) startProxy(ride *sim.Ride) (*proxy.Server, error) {
	host := proxy.LocalHost
	if *options.isOnLAN {
		host = proxy.AllInterfaces
	}
	proxyServer := proxy.NewServer(host, *options.port, ride.Condition)
	if err := proxyServer.Start(); err != nil {
		return nil, fmt.Errorf("starting proxy: %w", err)
	}
	for _, relay := range *options.udpRelays {
		if _, err := proxyServer.RelayUDP(relay.port, relay.destination); err != nil {
			_ = proxyServer.Stop() // The relay error is the one to report.
			return nil, err
		}
	}
	return proxyServer, nil
}

// chooseRide returns the ride to play: the one --ride names, or else a random shipped ride, on
// --line if given.
func (options rideOptions) chooseRide() (rides.Ride, error) {
	name := *options.rideName
	switch {
	case strings.HasSuffix(name, ".ndjson"):
		recorded, err := recording.Read(name)
		if err != nil {
			return rides.Ride{}, err
		}
		ride, _, err := recording.ToRide(recorded)
		if err != nil {
			return rides.Ride{}, fmt.Errorf("%s: %w", name, err)
		}
		ride.Name = strings.TrimSuffix(filepath.Base(name), ".ndjson")
		return ride, nil
	case strings.HasSuffix(name, ".json"):
		data, err := os.ReadFile(name)
		if err != nil {
			return rides.Ride{}, err
		}
		return rides.Parse(strings.TrimSuffix(filepath.Base(name), ".json"), data)
	case name != "":
		ride, ok := rides.Get(name)
		if !ok {
			return rides.Ride{}, fmt.Errorf("no ride named %q; `train-gap rides` lists them", name)
		}
		return ride, nil
	}

	var candidates []rides.Ride
	linesWithRides := map[string]bool{}
	for _, ride := range rides.All() {
		linesWithRides[ride.LineID] = true
		if *options.lineID == "" || ride.LineID == *options.lineID {
			candidates = append(candidates, ride)
		}
	}
	if len(candidates) == 0 {
		return rides.Ride{}, fmt.Errorf("no recorded rides on the %s yet (lines with rides: %s); docs/recordings.md says how to record one",
			*options.lineID, strings.Join(slices.Sorted(maps.Keys(linesWithRides)), ", "))
	}
	return candidates[rand.IntN(len(candidates))], nil
}

// newRide chooses a ride and starts playing it there and back.
func (options rideOptions) newRide() (*sim.Ride, rides.Ride, error) {
	chosen, err := options.chooseRide()
	if err != nil {
		return nil, rides.Ride{}, err
	}
	line := lines.Get(chosen.LineID)
	if line == nil {
		return nil, rides.Ride{}, fmt.Errorf("ride %s: line %q is not in the station dataset", chosen.Name, chosen.LineID)
	}
	timeline, err := rides.RoundTrip(chosen, line)
	if err != nil {
		return nil, rides.Ride{}, err
	}
	ride := sim.NewRide(line, timeline)
	ride.SetSpeed(*options.speed)
	ride.SetPaused(*options.isPaused)
	return ride, chosen, nil
}

// describeRide says what plays, name first, so that --ride can play it again:
// "3-nostrand-av-to-hoyt-st-2026-10-106d (the 3, Nostrand Av → Hoyt St, recorded Oct 2026 · Verizon)".
func describeRide(ride rides.Ride) string {
	return fmt.Sprintf("%s (the %s, %s, %s)", ride.Name, ride.LineID, ride.Route(lines.Get(ride.LineID)), ride.Source())
}

// listRides prints the shipped rides, one per line, in columns as wide as their longest entry.
func listRides() error {
	table := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, ride := range rides.All() {
		minutes := int(ride.Duration().Round(time.Minute).Minutes())
		fmt.Fprintf(table, "%s\t%s\t%s\t%2d min\t%s\n", ride.Name, ride.LineID, ride.Route(lines.Get(ride.LineID)), minutes, ride.Source())
	}
	return table.Flush()
}

func main() {
	switch {
	case len(os.Args) > 1 && os.Args[1] == "run":
		os.Exit(runCommand(os.Args[2:]))
	case len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version"):
		fmt.Println("train-gap", versionText())
	case len(os.Args) > 1 && os.Args[1] == "rides":
		if err := listRides(); err != nil {
			fmt.Fprintln(os.Stderr, "train-gap:", err)
			os.Exit(1)
		}
	default:
		runTerminalUI()
	}
}

// runTerminalUI shows the ride and runs the proxy until the user quits.
func runTerminalUI() {
	options := addRideFlags(flag.CommandLine, 1080)
	isDemo := flag.Bool("demo", false, "send a request through the proxy every second, to a small server on this computer, so the connection log shows what the ride does")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, usage)
		flag.PrintDefaults()
		fmt.Fprint(os.Stderr, examples)
	}
	flag.Parse()
	if flag.NArg() > 0 {
		// "train-gap --speed 4 run -- npm test" would otherwise open the terminal view and ignore the command.
		fmt.Fprintf(os.Stderr, "train-gap: unexpected %q; the subcommand comes first: train-gap run [flags] -- <command>\n", flag.Arg(0))
		os.Exit(2)
	}

	ride, chosen, err := options.newRide()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}

	proxyServer, err := options.startProxy(ride)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
	defer proxyServer.Stop()
	if *isDemo {
		startDemoTraffic(proxyServer.Port())
	}

	// The ride list offers every shipped ride, and the chosen one if it came from a file.
	choices := rides.All()
	current := slices.IndexFunc(choices, func(ride rides.Ride) bool { return ride.Name == chosen.Name })
	if current < 0 {
		choices, current = append(choices, chosen), len(choices)
	}
	program := tea.NewProgram(tui.NewModel(ride, proxyServer, choices, current), tea.WithAltScreen())
	if _, err := program.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "Error running TUI: %v\nWithout a terminal (a script, CI), use: train-gap run -- <command>\n", err)
		os.Exit(1)
	}
}

// demoInterval is how often --demo starts a request, as a busy app might.
const demoInterval = time.Second

// demoTimeout is each --demo request's own timeout, as an app has one. The proxy never fails a
// request in a tunnel; it waits. So in a tunnel longer than this, the log shows the requests fail.
const demoTimeout = 10 * time.Second

// demoBodySize is the size of each --demo response in bytes: enough to take a moment when the
// ride limits the download speed.
const demoBodySize = 100 * 1024

// startDemoTraffic starts a small HTTPS server on 127.0.0.1 and sends it a request through the
// proxy every demoInterval, so that the connection log shows the ride without the user's own app.
// The server is on this computer, so the demo works offline and every delay comes from the ride.
// Both run until the program exits.
//
// HTTPS goes through the proxy as a CONNECT tunnel, as most apps' traffic does. The proxy dials
// for a CONNECT with the request's context, so a request that times out while it waits for
// service shows as failed. A SOCKS5 or plain HTTP dial goes on after the client has left.
func startDemoTraffic(proxyPort int) {
	body := make([]byte, demoBodySize)
	// ponytail: httptest gives a TLS server on 127.0.0.1 and a client that trusts it. It runs until
	// the program exits. It panics if it cannot listen on 127.0.0.1, where the proxy already listens.
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write(body) // A failed write means the client timed out; the log shows it.
	}))
	// A request that times out ends its TLS handshake early, and the server would log that over the
	// terminal view.
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", proxyPort)})
	transport.DisableKeepAlives = true // Each request opens its own tunnel: one row in the log.
	client := &http.Client{Timeout: demoTimeout, Transport: transport}
	go func() {
		for {
			go fetchDemoPage(client, server.URL)
			time.Sleep(demoInterval)
		}
	}()
}

// fetchDemoPage downloads one demo response. Errors are not reported: the connection log shows
// what happened to each request.
func fetchDemoPage(client *http.Client, address string) {
	response, err := client.Get(address)
	if err != nil {
		// Go keeps dialing for a request that timed out, for a later request to use. This cancels
		// that dial, so the client leaves and the log shows the request failed at its timeout.
		client.CloseIdleConnections()
		return
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body) // A cut-off body is a timeout, shown in the log.
}

// runCommand runs one command with its proxy environment set to the simulator, while the ride
// plays, and returns the command's exit code. Each change of stop or service is printed to stderr,
// so a failure in the command's output can be matched to the moment it happened.
func runCommand(arguments []string) int {
	flags := flag.NewFlagSet("run", flag.ExitOnError)
	options := addRideFlags(flags, 0)
	flags.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: train-gap run [flags] -- <command> [arguments]")
		flags.PrintDefaults()
	}
	_ = flags.Parse(arguments) // ExitOnError: Parse exits on bad flags.
	command := flags.Args()
	if len(command) == 0 {
		flags.Usage()
		return 2
	}

	ride, chosen, err := options.newRide()
	if err != nil {
		fmt.Fprintln(os.Stderr, "train-gap:", err)
		return 2
	}
	proxyServer, err := options.startProxy(ride)
	if err != nil {
		fmt.Fprintln(os.Stderr, "train-gap:", err)
		return 2
	}
	defer proxyServer.Stop()

	// The proxy speaks SOCKS5 and HTTP on one port. An http:// URL works with the most clients:
	// curl, Go, Python's requests, pip, npm, git, and Node (with NODE_USE_ENV_PROXY, Node 22.21+
	// and 24.5+). Clients skip the proxy for hosts in NO_PROXY; Go and Ruby always skip localhost.
	proxyURL := fmt.Sprintf("http://127.0.0.1:%d", proxyServer.Port())
	child := exec.Command(command[0], command[1:]...)
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	child.Env = append(os.Environ(), "NODE_USE_ENV_PROXY=1")
	for _, name := range []string{"ALL_PROXY", "all_proxy", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		child.Env = append(child.Env, name+"="+proxyURL)
	}

	fmt.Fprintf(os.Stderr, "train-gap: riding %s; proxy %s\n", describeRide(chosen), proxyURL)
	if *options.isOnLAN {
		fmt.Fprintf(os.Stderr, "train-gap: on your network at %s\n", proxyServer.URL())
	}
	udpHost := "127.0.0.1"
	if address := proxyServer.NetworkAddress(); address != "" {
		udpHost = address
	}
	for _, relay := range *options.udpRelays {
		fmt.Fprintf(os.Stderr, "train-gap: UDP %s:%d -> %s\n", udpHost, relay.port, relay.destination)
	}
	stopLogging := make(chan struct{})
	go logRide(ride, os.Stderr, stopLogging)
	// Ctrl-C reaches the command from the terminal, so train-gap only waits for the command to end.
	// SIGTERM (a cancelled CI job) reaches train-gap only, so pass it on. Do not pass on SIGINT: a
	// second one makes some test runners quit at once.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	err = child.Start()
	if err == nil {
		go func() {
			for received := range signals {
				if received == syscall.SIGTERM {
					_ = child.Process.Signal(received) // Fails only after the command ended; Wait returns then.
				}
			}
		}()
		err = child.Wait()
		// A command that never used the proxy passes without riding. Say so, or a green test misleads.
		if proxyServer.GetStats().Connections == 0 {
			fmt.Fprintln(os.Stderr, "train-gap: the command made no connection through the proxy, so it did not ride. Does it read HTTPS_PROXY (aiohttp needs trust_env=True)? Hosts in NO_PROXY skip the proxy, and Go and Ruby clients skip localhost.")
		}
	}
	signal.Stop(signals)
	close(signals)
	close(stopLogging)

	var exitError *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exitError):
		// ExitCode is -1 for a command that a signal ended. Report 128 + the signal, as a shell does.
		if status, ok := exitError.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exitError.ExitCode()
	default:
		fmt.Fprintln(os.Stderr, "train-gap:", err)
		return 127 // The shell's code for a command that could not run.
	}
}

// How often logRide checks the ride. Fine enough to place a change within the second.
const rideLogInterval = 200 * time.Millisecond

// logRide writes a line whenever the train reaches a new stop or run, or the service changes.
func logRide(ride *sim.Ride, output io.Writer, stop <-chan struct{}) {
	lastPhaseIndex, lastDescription := -1, ""
	ticker := time.NewTicker(rideLogInterval)
	defer ticker.Stop()
	for {
		phase, phaseIndex, offset := ride.Position()
		description := phase.ConditionAt(offset).Describe()
		if phaseIndex != lastPhaseIndex || description != lastDescription {
			fmt.Fprintf(output, "train-gap %s  %s: %s\n", formatElapsed(ride.Elapsed()), describePlace(ride.Line(), phase), description)
			lastPhaseIndex, lastDescription = phaseIndex, description
		}
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
	}
}

// describePlace names where the train is: "at Bedford Av" or "Bedford Av -> Lorimer St".
func describePlace(line *lines.Line, phase sim.Phase) string {
	from := line.Stations[phase.FromIndex].ShortName
	if phase.Kind == sim.AtStation {
		return "at " + from
	}
	return from + " -> " + line.Stations[phase.ToIndex].ShortName
}

// formatElapsed shows simulated time as minutes:seconds.
func formatElapsed(elapsed time.Duration) string {
	seconds := int(elapsed.Round(time.Second).Seconds())
	return fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
}
