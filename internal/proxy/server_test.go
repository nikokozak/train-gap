package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nikokozak/train-gap/internal/sim"
)

// A condition the test switches by hand, with no added latency.
func switchableCondition() (func() sim.Condition, *atomic.Bool) {
	var isConnected atomic.Bool
	isConnected.Store(true)
	return func() sim.Condition { return sim.Condition{IsConnected: isConnected.Load()} }, &isConnected
}

func startProxy(t *testing.T, currentCondition func() sim.Condition) *Server {
	t.Helper()
	server := NewServer(LocalHost, 0, currentCondition)
	if err := server.Start(); err != nil {
		t.Fatalf("Start() error: %v", err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	return server
}

// startEchoServer returns the address of a TCP server that sends back everything it receives.
func startEchoServer(t *testing.T) *net.TCPAddr {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(conn, conn)
				_ = conn.Close() // After the client's end of stream: the client sees ours.
			}()
		}
	}()
	return listener.Addr().(*net.TCPAddr)
}

// dialThroughProxy opens a connection to destination with a minimal SOCKS5 handshake
// (no authentication, CONNECT to an IPv4 address).
func dialThroughProxy(t *testing.T, proxyPort int, destination *net.TCPAddr) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(proxyPort)), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	greetingReply := make([]byte, 2)
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, greetingReply); err != nil || greetingReply[1] != 0 {
		t.Fatalf("SOCKS5 greeting reply %v, error %v", greetingReply, err)
	}
	request := append([]byte{5, 1, 0, 1}, destination.IP.To4()...)
	request = append(request, byte(destination.Port>>8), byte(destination.Port))
	connectReply := make([]byte, 10)
	if _, err := conn.Write(request); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, connectReply); err != nil || connectReply[1] != 0 {
		t.Fatalf("SOCKS5 connect reply %v, error %v", connectReply, err)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn
}

func TestServerStartStopAndStats(t *testing.T) {
	currentCondition, _ := switchableCondition()
	server := startProxy(t, currentCondition)

	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(server.Port())), 500*time.Millisecond)
	if err != nil {
		t.Fatalf("DialTimeout error: %v", err)
	}
	_ = conn.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if server.GetStats().Connections >= 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected Connections >= 1; got %#v", server.GetStats())
}

// During a blackout, data waits instead of failing, and arrives intact when service returns:
// what an app sees from TCP in a subway tunnel.
func TestBlackoutStallsWithoutLosingData(t *testing.T) {
	currentCondition, isConnected := switchableCondition()
	server := startProxy(t, currentCondition)
	conn := dialThroughProxy(t, server.Port(), startEchoServer(t))

	isConnected.Store(false)
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatalf("write during blackout: %v", err)
	}

	reply := make([]byte, 5)
	_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if n, err := conn.Read(reply); err == nil {
		t.Fatalf("got %q during the blackout; want the data held back", reply[:n])
	}

	isConnected.Store(true)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("after service returned: %v", err)
	}
	if string(reply) != "hello" {
		t.Fatalf("got %q after the blackout; want %q", reply, "hello")
	}

	// The request log shows the stall and the bytes.
	connections := server.RecentConnections()
	if len(connections) != 1 || !connections[0].IsConnected || connections[0].IsWaiting ||
		connections[0].Stalled < 250*time.Millisecond || connections[0].BytesReceived != 5 {
		t.Fatalf("request log = %+v; want one connection that stalled and then received 5 bytes", connections)
	}
}

// The end of a stream passes through SOCKS5 both ways: the client's half-close reaches the
// destination, and the destination's close reaches the client. A client that reads until the
// connection closes (a body without Content-Length) would otherwise wait for its own timeout.
func TestEndOfStreamReachesBothSides(t *testing.T) {
	currentCondition, _ := switchableCondition()
	server := startProxy(t, currentCondition)
	conn := dialThroughProxy(t, server.Port(), startEchoServer(t))

	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	reply, err := io.ReadAll(conn)
	if err != nil || string(reply) != "hello" {
		t.Fatalf("got %q, error %v; want %q, then the end of the stream", reply, err, "hello")
	}
}

// A connection opened during a blackout waits for service rather than failing.
func TestDialWaitsForService(t *testing.T) {
	currentCondition, isConnected := switchableCondition()
	isConnected.Store(false)
	server := startProxy(t, currentCondition)
	go func() {
		time.Sleep(300 * time.Millisecond)
		isConnected.Store(true)
	}()

	started := time.Now()
	conn := dialThroughProxy(t, server.Port(), startEchoServer(t))
	if waited := time.Since(started); waited < 250*time.Millisecond {
		t.Fatalf("connected after %v during a blackout; want a wait for service", waited)
	}
	if _, err := conn.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
}

// HTTP clients use the same port: CONNECT for https:// URLs, and a plain request with the full URL
// for http:// URLs.
func TestHTTPProxy(t *testing.T) {
	currentCondition, _ := switchableCondition()
	server := startProxy(t, currentCondition)
	proxyURL := &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(server.Port()))}

	handler := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(writer, "through the proxy")
	})
	for _, destination := range []*httptest.Server{httptest.NewServer(handler), httptest.NewTLSServer(handler)} {
		t.Cleanup(destination.Close)
		client := destination.Client()
		client.Transport.(*http.Transport).Proxy = http.ProxyURL(proxyURL)
		client.Timeout = 2 * time.Second

		response, err := client.Get(destination.URL)
		if err != nil {
			t.Fatalf("GET %s: %v", destination.URL, err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || string(body) != "through the proxy" {
			t.Fatalf("GET %s: body %q, error %v", destination.URL, body, err)
		}
	}
	if connections := server.GetStats().Connections; connections < 2 {
		t.Fatalf("proxy saw %d connections; want both requests to go through it", connections)
	}
}

// network builds an interface address as net.InterfaceAddrs reports it: the host's own address
// with its network's mask.
func network(t *testing.T, cidr string) *net.IPNet {
	t.Helper()
	address, parsed, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatal(err)
	}
	parsed.IP = address
	return parsed
}

func TestFirstPrivateIPv4(t *testing.T) {
	tests := []struct {
		name      string
		addresses []string
		want      string
	}{
		{"Wi-Fi after loopback and IPv6", []string{"127.0.0.1/8", "fe80::1/64", "192.168.1.23/24"}, "192.168.1.23/24"},
		{"a public address is not on the local network", []string{"203.0.113.5/24", "10.0.0.7/8"}, "10.0.0.7/8"},
		{"none", []string{"127.0.0.1/8"}, ""},
	}
	for _, test := range tests {
		var addresses []net.Addr
		for _, cidr := range test.addresses {
			addresses = append(addresses, network(t, cidr))
		}
		got := ""
		if found := firstPrivateIPv4(addresses); found != nil {
			got = found.String()
		}
		if got != test.want {
			t.Errorf("%s: firstPrivateIPv4() = %q; want %q", test.name, got, test.want)
		}
	}
}

func TestIsWiFiOrEthernet(t *testing.T) {
	for name, want := range map[string]bool{
		"en0": true, "eth0": true, "enp3s0": true, "wlan0": true, "wlp2s0": true, "Wi-Fi": true, "Ethernet 2": true,
		"lo0": false, "utun3": false, "tun0": false, "bridge100": false, "docker0": false, "awdl0": false,
	} {
		if got := isWiFiOrEthernet(name); got != want {
			t.Errorf("isWiFiOrEthernet(%q) = %v; want %v", name, got, want)
		}
	}
}

// With --lan, only this computer and its Wi-Fi or Ethernet network may connect.
func TestIsAllowedClient(t *testing.T) {
	onLAN := &Server{localNetwork: network(t, "192.168.1.23/24")}
	localOnly := &Server{}
	tests := []struct {
		server *Server
		client string
		want   bool
	}{
		{onLAN, "127.0.0.1", true},
		{onLAN, "192.168.1.50", true},
		{onLAN, "10.8.0.2", false}, // A VPN peer.
		{onLAN, "203.0.113.5", false},
		{localOnly, "127.0.0.1", true},
		{localOnly, "192.168.1.50", false},
	}
	for _, test := range tests {
		address := &net.TCPAddr{IP: net.ParseIP(test.client), Port: 50000}
		if got := test.server.isAllowedClient(address); got != test.want {
			t.Errorf("localNetwork %v, client %s: allowed %v; want %v", test.server.localNetwork, test.client, got, test.want)
		}
	}
}

// A device on the network cannot reach this computer's localhost through the proxy; this computer can.
func TestRemoteClientCannotReachLocalhost(t *testing.T) {
	destination, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer destination.Close()
	go func() {
		for {
			conn, err := destination.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	server := NewServer(LocalHost, 0, func() sim.Condition { return sim.Condition{IsConnected: true} })
	tests := []struct {
		client    net.Addr
		isRefused bool
	}{
		{&net.TCPAddr{IP: net.ParseIP("192.168.1.50"), Port: 50000}, true},
		{&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 50000}, false},
		{nil, true}, // No client recorded: refused, not allowed.
	}
	for _, test := range tests {
		conn, err := server.shapedDial(withClient(context.Background(), test.client), "tcp", destination.Addr().String())
		if conn != nil {
			_ = conn.Close()
		}
		if isRefused := errors.Is(err, errLocalhostRefused); isRefused != test.isRefused {
			t.Errorf("client %v: refused %v (error %v); want refused %v", test.client, isRefused, err, test.isRefused)
		}
	}
}

// A connection that this computer opened to its localhost stays open for reuse. A device on the
// network asking for the same address must not get it: reuse would skip the destination check.
func TestNetworkClientCannotReuseALocalhostConnection(t *testing.T) {
	destination := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(writer, "private")
	}))
	defer destination.Close()
	server := startProxy(t, func() sim.Condition { return sim.Condition{IsConnected: true} })
	statusFor := func(client string) int {
		recorder := httptest.NewRecorder()
		proxyRequest := httptest.NewRequest(http.MethodGet, destination.URL, nil)
		clientAddress := &net.TCPAddr{IP: net.ParseIP(client), Port: 50000}
		server.httpServer.Handler.ServeHTTP(recorder, proxyRequest.WithContext(withClient(proxyRequest.Context(), clientAddress)))
		return recorder.Code
	}
	if status := statusFor("127.0.0.1"); status != http.StatusOK {
		t.Fatalf("this computer: status %d; want 200", status)
	}
	if status := statusFor("192.168.1.50"); status != http.StatusBadGateway {
		t.Fatalf("a device on the network, after this computer: status %d; want 502", status)
	}
}

// startSendingServer accepts connections and sends size bytes on each, then closes it.
func startSendingServer(t *testing.T, size int) *net.TCPAddr {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = conn.Write(make([]byte, size)) // The test reads what arrives; a failed write shows there.
			}()
		}
	}()
	return listener.Addr().(*net.TCPAddr)
}

// downloadThroughProxy reads size bytes from a sending server through the proxy, and returns how
// long it took and how many bytes arrived.
func downloadThroughProxy(t *testing.T, server *Server, destination *net.TCPAddr, size int64) (time.Duration, int64) {
	t.Helper()
	conn := dialThroughProxy(t, server.Port(), destination)
	started := time.Now()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	received, err := io.CopyN(io.Discard, conn, size)
	if err != nil {
		t.Errorf("download: %v", err)
	}
	return time.Since(started), received
}

// The delay holds each chunk back, but chunks do not wait behind each other: with 100 ms each way,
// 2 MB (64 chunks) arrives in about 100 ms more than it takes, not 64 x 100 ms.
func TestDelayDoesNotLimitDownloadSpeed(t *testing.T) {
	server := startProxy(t, func() sim.Condition { return sim.Condition{IsConnected: true, Latency: 100 * time.Millisecond} })
	elapsed, received := downloadThroughProxy(t, server, startSendingServer(t, 2_000_000), 2_000_000)
	if received != 2_000_000 {
		t.Fatalf("received %d bytes; want 2000000", received)
	}
	if elapsed < 90*time.Millisecond || elapsed > 1500*time.Millisecond {
		t.Fatalf("2 MB with 100 ms delay took %v; want about 100 ms more than the transfer, far below 6.4 s", elapsed)
	}
}

// The download speed is one limit for all connections, as the phone has one radio link: two
// downloads of 100 kB at 200 kB/s take about 1 s together.
func TestDownloadLimitIsShared(t *testing.T) {
	server := startProxy(t, func() sim.Condition { return sim.Condition{IsConnected: true, DownloadBytesPerSecond: 200_000} })
	destination := startSendingServer(t, 100_000)

	elapsed, received := downloadThroughProxy(t, server, destination, 100_000)
	if received != 100_000 || elapsed < 400*time.Millisecond || elapsed > 900*time.Millisecond {
		t.Fatalf("one download: %d bytes in %v; want 100000 in about 500 ms", received, elapsed)
	}

	started := time.Now()
	var group sync.WaitGroup
	for range 2 {
		group.Go(func() { downloadThroughProxy(t, server, destination, 100_000) })
	}
	group.Wait()
	if elapsed := time.Since(started); elapsed < 850*time.Millisecond || elapsed > 1600*time.Millisecond {
		t.Fatalf("two downloads together took %v; want about 1 s at the shared 200 kB/s", elapsed)
	}
}

// Waits for service can overlap; the stall runs from the first start to the last stop.
func TestOverlappingWaitsCountOnce(t *testing.T) {
	record := &connectionRecord{}
	record.startWaiting()
	record.startWaiting()
	record.stopWaiting()
	if connection := record.snapshot(time.Now()); !connection.IsWaiting {
		t.Fatal("not waiting while one wait is still open")
	}
	record.stopWaiting()
	if connection := record.snapshot(time.Now()); connection.IsWaiting || connection.Stalled > time.Second {
		t.Fatalf("after both waits: waiting %v, stalled %v; want not waiting and a short stall", connection.IsWaiting, connection.Stalled)
	}
}

// An idle connection in a blackout has nothing to hold back, so the log must not show it waiting.
func TestIdleConnectionInABlackoutIsNotWaiting(t *testing.T) {
	currentCondition, isConnected := switchableCondition()
	server := startProxy(t, currentCondition)
	listener, err := net.Listen("tcp", "127.0.0.1:0") // Accepts and sends nothing: an idle connection.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()
	dialThroughProxy(t, server.Port(), listener.Addr().(*net.TCPAddr))

	isConnected.Store(false)
	time.Sleep(300 * time.Millisecond)
	connections := server.RecentConnections()
	if len(connections) != 1 || connections[0].IsWaiting || connections[0].Stalled > 0 {
		t.Fatalf("request log = %+v; want one idle connection, not waiting", connections)
	}
}

// A blackout that starts while a chunk is half handed out holds the rest of it.
func TestBlackoutHoldsTheRestOfAChunk(t *testing.T) {
	currentCondition, isConnected := switchableCondition()
	proxyEnd, destinationEnd := net.Pipe()
	conn := (&Server{currentCondition: currentCondition}).newShapedConn(proxyEnd, &connectionRecord{})
	defer conn.Close()
	go func() { _, _ = destinationEnd.Write(make([]byte, chunkSize)) }() // The test reads what arrives.

	if n, err := conn.Read(make([]byte, 4096)); n != 4096 || err != nil {
		t.Fatalf("first read: %d bytes, %v; want 4096", n, err)
	}
	isConnected.Store(false)
	result := make(chan int, 1)
	go func() {
		n, _ := conn.Read(make([]byte, 4096)) // An error after Close does not matter here.
		result <- n
	}()
	select {
	case n := <-result:
		t.Fatalf("read %d bytes during the blackout; want the rest held back", n)
	case <-time.After(300 * time.Millisecond):
	}
	isConnected.Store(true)
	select {
	case n := <-result:
		if n != 4096 {
			t.Fatalf("after the blackout: %d bytes; want 4096", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the rest of the chunk did not come after service returned")
	}
}

// The limit hands out what is ready and books nothing ahead, so a new speed takes effect at once:
// at 125 bytes per second a read gets a few bytes, and after the limit lifts the rest comes at once.
func TestLimitChangeTakesEffectAtOnce(t *testing.T) {
	var bytesPerSecond atomic.Int64
	bytesPerSecond.Store(125) // 1 kbit/s, the slowest a ride can record.
	currentCondition := func() sim.Condition {
		return sim.Condition{IsConnected: true, DownloadBytesPerSecond: bytesPerSecond.Load()}
	}
	proxyEnd, destinationEnd := net.Pipe()
	conn := (&Server{currentCondition: currentCondition}).newShapedConn(proxyEnd, &connectionRecord{})
	defer conn.Close()
	go func() { _, _ = destinationEnd.Write(make([]byte, 1000)) }() // The test reads what arrives.

	started := time.Now()
	n, err := conn.Read(make([]byte, 1000))
	if err != nil || n == 0 || n > 13 || time.Since(started) > 300*time.Millisecond {
		t.Fatalf("at 125 B/s: %d bytes in %v (%v); want about 12 bytes in about 100 ms", n, time.Since(started), err)
	}
	bytesPerSecond.Store(0) // No limit from now on.
	started = time.Now()
	if rest, err := io.ReadFull(conn, make([]byte, 1000-n)); err != nil || time.Since(started) > 200*time.Millisecond {
		t.Fatalf("after the limit lifted: %d bytes in %v (%v); want the rest at once", rest, time.Since(started), err)
	}
}

// A download larger than the delay line (4 MB) keeps flowing at full speed.
func TestDownloadLargerThanTheDelayLine(t *testing.T) {
	server := startProxy(t, func() sim.Condition { return sim.Condition{IsConnected: true, Latency: 100 * time.Millisecond} })
	elapsed, received := downloadThroughProxy(t, server, startSendingServer(t, 12_000_000), 12_000_000)
	if received != 12_000_000 || elapsed > 2*time.Second {
		t.Fatalf("12 MB with 100 ms delay: %d bytes in %v; want all of it in well under 2 s", received, elapsed)
	}
}

// Reads that were waiting for the limit and then closed leave nothing behind: a new download at
// the same slow speed gets its first bytes at once, not after the closed reads' turns.
func TestClosedReadsLeaveNoTurnsBehind(t *testing.T) {
	server := &Server{currentCondition: func() sim.Condition { return sim.Condition{IsConnected: true, DownloadBytesPerSecond: 125} }}
	var waiting []*shapedConn
	for range 20 {
		proxyEnd, destinationEnd := net.Pipe()
		conn := server.newShapedConn(proxyEnd, &connectionRecord{})
		waiting = append(waiting, conn)
		go func() { _, _ = destinationEnd.Write(make([]byte, 1000)) }() // Read until Close.
		go func() { _, _ = io.ReadAll(conn) }()                         // Ends with the Close below.
	}
	time.Sleep(50 * time.Millisecond)
	for _, conn := range waiting {
		_ = conn.Close()
	}

	proxyEnd, destinationEnd := net.Pipe()
	conn := server.newShapedConn(proxyEnd, &connectionRecord{})
	defer conn.Close()
	go func() { _, _ = destinationEnd.Write(make([]byte, 1000)) }() // The test reads what arrives.
	started := time.Now()
	if n, err := conn.Read(make([]byte, 1000)); n == 0 || err != nil || time.Since(started) > 300*time.Millisecond {
		t.Fatalf("a new download after 20 closed ones: %d bytes in %v (%v); want its first bytes at once", n, time.Since(started), err)
	}
}
