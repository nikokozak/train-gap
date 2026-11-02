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
			go func() { _, _ = io.Copy(conn, conn) }()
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
