// Package proxy is a SOCKS5 and HTTP proxy that applies the simulated network condition to every
// connection.
package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/armon/go-socks5"
	"github.com/nikokozak/train-gap/internal/sim"
)

// While there is no service, connections check this often whether it has returned. The condition
// changes with simulated time, so there is no event to wait on; a blackout lasts tens of seconds.
const blackoutPollInterval = 100 * time.Millisecond

// Stats counts traffic through the proxy.
type Stats struct {
	Connections int64
	BytesSent   int64
	BytesRecv   int64
}

// How many connections the request log keeps, newest first.
const recentConnectionLimit = 50

// The hosts the proxy can listen on.
const (
	// LocalHost accepts connections from this computer only. It is the default.
	LocalHost = "127.0.0.1"
	// AllInterfaces also accepts phones and other devices on this computer's Wi-Fi or Ethernet
	// network (--lan): IPv4 clients on that network only. They can reach anything this computer
	// can, except its localhost.
	AllInterfaces = "0.0.0.0"
)

// Server is a local proxy that shapes traffic with the current condition. One port speaks
// both SOCKS5 and HTTP (CONNECT, and plain requests with a full URL), because many clients only
// support one of the two: Node's fetch and Python's requests only use an http:// proxy.
type Server struct {
	host             string     // LocalHost or AllInterfaces.
	localNetwork     *net.IPNet // With AllInterfaces: this computer's Wi-Fi or Ethernet address and network.
	port             int
	currentCondition func() sim.Condition
	listener         net.Listener
	socksServer      *socks5.Server
	httpServer       *http.Server
	httpConnections  *connectionQueue // Accepted connections that start with an HTTP request.
	udpRelays        []*udpRelay
	downloadLimit    rateLimit // Shared by all connections: the phone has one radio link.
	stats            Stats
	running          bool
	mu               sync.Mutex

	recentMu sync.Mutex
	recent   []*connectionRecord // Oldest first, at most recentConnectionLimit.
}

// NewServer creates a proxy on host (LocalHost or AllInterfaces) and port (0 picks a free port).
// currentCondition is called for every chunk of data, so it must be fast and safe for concurrent use.
func NewServer(host string, port int, currentCondition func() sim.Condition) *Server {
	return &Server{host: host, port: port, currentCondition: currentCondition}
}

// Start begins accepting connections in the background.
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		return fmt.Errorf("server already running")
	}

	if s.host == AllInterfaces {
		localNetwork, err := findLocalNetwork()
		if err != nil {
			return err
		}
		s.localNetwork = localNetwork
	}

	conf := &socks5.Config{
		Dial:     s.shapedDial,
		Resolver: passNamesThrough{},
		Rules:    recordClient{},
		// Failed connections are normal here; the library would print them over the TUI.
		Logger: log.New(io.Discard, "", 0),
	}

	socksServer, err := socks5.New(conf)
	if err != nil {
		return fmt.Errorf("failed to create SOCKS5 server: %w", err)
	}
	s.socksServer = socksServer

	// tcp4: on 0.0.0.0, "tcp" would also listen on IPv6, where a public address can reach past the
	// local network.
	listener, err := net.Listen("tcp4", net.JoinHostPort(s.host, strconv.Itoa(s.port)))
	if err != nil {
		return fmt.Errorf("failed to listen on port %d: %w", s.port, err)
	}
	s.listener = listener
	if s.port == 0 {
		if addr, ok := listener.Addr().(*net.TCPAddr); ok {
			s.port = addr.Port
		}
	}

	s.httpConnections = &connectionQueue{connections: make(chan net.Conn), closed: make(chan struct{}), address: listener.Addr()}
	newForwarder := func() *httputil.ReverseProxy {
		return &httputil.ReverseProxy{
			// A proxy request names its destination in the URL, so there is nothing to rewrite.
			Rewrite: func(*httputil.ProxyRequest) {},
			// Proxy is nil: the forwarder must not send requests back through a proxy from the environment.
			// Idle connections close as with http.DefaultTransport; each one holds a read-ahead buffer.
			Transport: &http.Transport{DialContext: s.shapedDial, IdleConnTimeout: 90 * time.Second},
			ErrorLog:  log.New(io.Discard, "", 0),
		}
	}
	// Two connection pools. A forwarder keeps connections open for reuse, and a reused connection
	// does not dial, so refuseLoopback never sees it: a connection that this computer opened to its
	// own localhost must never carry a request from a device on the network.
	localForwarder, networkForwarder := newForwarder(), newForwarder()
	s.httpServer = &http.Server{
		Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			switch {
			case request.Method == http.MethodConnect:
				s.serveConnect(writer, request)
			case isLocalClient(request.Context()):
				localForwarder.ServeHTTP(writer, request)
			default:
				networkForwarder.ServeHTTP(writer, request)
			}
		}),
		ErrorLog: log.New(io.Discard, "", 0),
		// shapedDial needs to know where each request comes from.
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			return withClient(ctx, conn.RemoteAddr())
		},
	}
	// Serve returns when Stop closes the queue; the error only says that.
	go func() { _ = s.httpServer.Serve(s.httpConnections) }()

	s.running = true
	go s.acceptLoop()
	return nil
}

// acceptLoop accepts incoming connections
func (s *Server) acceptLoop() {
	var backoff time.Duration
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			// Check if we're shutting down
			s.mu.Lock()
			running := s.running
			s.mu.Unlock()
			if !running {
				return
			}

			// Avoid busy-looping on repeated Accept errors.
			// net.Error.Temporary is deprecated but still used by net.Listener implementations.
			if ne, ok := err.(net.Error); ok && ne.Temporary() {
				if backoff == 0 {
					backoff = 10 * time.Millisecond
				} else {
					backoff *= 2
					if backoff > 500*time.Millisecond {
						backoff = 500 * time.Millisecond
					}
				}
				time.Sleep(backoff)
				continue
			}

			// Non-temporary error while still running; sleep briefly to avoid pegging CPU.
			time.Sleep(50 * time.Millisecond)
			continue
		}

		backoff = 0
		if !s.isAllowedClient(conn.RemoteAddr()) {
			_ = conn.Close() // Neither this computer nor its local network.
			continue
		}
		atomic.AddInt64(&s.stats.Connections, 1)
		go s.serveConnection(conn)
	}
}

// The first byte of a SOCKS5 greeting is the protocol version. An HTTP request starts with a letter.
const socks5Version = 0x05

// serveConnection reads the first byte to tell SOCKS5 from HTTP, then hands the connection over.
func (s *Server) serveConnection(conn net.Conn) {
	reader := bufio.NewReader(conn)
	firstByte, err := reader.Peek(1)
	if err != nil {
		_ = conn.Close() // The client left before it sent anything.
		return
	}
	peeked := &peekedConn{Conn: conn, reader: reader}
	if firstByte[0] == socks5Version {
		// The error only says how the client's connection ended; a stall that the client
		// gave up on is expected behavior, not a proxy failure.
		_ = s.socksServer.ServeConn(peeked)
		return
	}
	select {
	case s.httpConnections.connections <- peeked:
	case <-s.httpConnections.closed:
		_ = conn.Close()
	}
}

// serveConnect opens a tunnel for an HTTP CONNECT request: it dials the destination like SOCKS5
// does, answers 200, and copies bytes both ways.
func (s *Server) serveConnect(writer http.ResponseWriter, request *http.Request) {
	destination, err := s.shapedDial(request.Context(), "tcp", request.Host)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadGateway)
		return
	}
	defer destination.Close()

	hijacker, ok := writer.(http.Hijacker)
	if !ok {
		http.Error(writer, "the connection cannot be taken over", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		return // The client is gone.
	}
	defer client.Close()
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}

	// ponytail: when either side ends, both close. A client that half-closes and still waits for
	// data would lose the rest; TLS clients do not do that. Add CloseWrite handling if one does.
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(destination, buffered.Reader) // The reader holds any bytes sent after CONNECT.
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, destination)
		done <- struct{}{}
	}()
	<-done
}

// passNamesThrough leaves host names to shapedDial. The SOCKS5 library would otherwise look them
// up before the dial: without waiting for service, and showing only an address in the request log.
type passNamesThrough struct{}

func (passNamesThrough) Resolve(ctx context.Context, name string) (context.Context, net.IP, error) {
	return ctx, nil, nil
}

// shapedDial opens the connection to the destination the way a phone would: it waits for
// service, pays the latency once, and returns a connection that keeps applying the condition.
// The DNS lookup, if any, happens after the wait, as it would on the phone.
func (s *Server) shapedDial(ctx context.Context, network, addr string) (net.Conn, error) {
	record := s.recordConnection(addr)
	if err := waitForService(ctx.Done(), s.currentCondition, record); err != nil {
		record.fail()
		return nil, err
	}
	if err := sleepWithCancel(ctx.Done(), s.currentCondition().Latency); err != nil {
		record.fail()
		return nil, err
	}

	dialer := &net.Dialer{Timeout: 30 * time.Second}
	if !isLocalClient(ctx) {
		dialer.Control = refuseLoopback
	}
	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		record.fail()
		return nil, err
	}
	record.connect()
	return s.newShapedConn(conn, record), nil
}

// newShapedConn wraps a connection to a destination in the server's condition and download limit.
func (s *Server) newShapedConn(conn net.Conn, record *connectionRecord) *shapedConn {
	return &shapedConn{
		Conn:             conn,
		currentCondition: s.currentCondition,
		downloadLimit:    &s.downloadLimit,
		stats:            &s.stats,
		record:           record,
		closed:           make(chan struct{}),
		arriving:         make(chan arrivingChunk, chunksInFlight),
	}
}

// recordConnection adds a connection to the request log.
func (s *Server) recordConnection(destination string) *connectionRecord {
	record := &connectionRecord{destination: destination, openedAt: time.Now()}
	s.recentMu.Lock()
	defer s.recentMu.Unlock()
	s.recent = append(s.recent, record)
	if len(s.recent) > recentConnectionLimit {
		s.recent = s.recent[len(s.recent)-recentConnectionLimit:]
	}
	return record
}

// RecentConnections returns the request log, newest first.
func (s *Server) RecentConnections() []Connection {
	s.recentMu.Lock()
	records := append([]*connectionRecord(nil), s.recent...)
	s.recentMu.Unlock()

	now := time.Now()
	connections := make([]Connection, len(records))
	for index, record := range records {
		connections[len(records)-1-index] = record.snapshot(now)
	}
	return connections
}

// Stop stops accepting connections and closes the UDP relays.
func (s *Server) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, relay := range s.udpRelays {
		relay.close()
	}
	s.udpRelays = nil
	if !s.running {
		return nil
	}

	s.running = false
	// Close only says that the queue was already closed; the listener error below is the one to report.
	_ = s.httpServer.Close()
	return s.listener.Close()
}

// GetStats returns proxy statistics
func (s *Server) GetStats() Stats {
	return Stats{
		Connections: atomic.LoadInt64(&s.stats.Connections),
		BytesSent:   atomic.LoadInt64(&s.stats.BytesSent),
		BytesRecv:   atomic.LoadInt64(&s.stats.BytesRecv),
	}
}

// Port returns the port the server is running on
func (s *Server) Port() int {
	return s.port
}

// URL is the proxy's address to give people: on localhost, or with AllInterfaces, on this
// computer's Wi-Fi or Ethernet address, which a phone on the same network can use.
func (s *Server) URL() string {
	host := "localhost"
	if address := s.NetworkAddress(); address != "" {
		host = address
	}
	return fmt.Sprintf("http://%s:%d", host, s.Port())
}

// NetworkAddress is this computer's Wi-Fi or Ethernet address that devices on the network use,
// or "" when the proxy accepts this computer only.
func (s *Server) NetworkAddress() string {
	if s.localNetwork == nil {
		return ""
	}
	return s.localNetwork.IP.String()
}

// isAllowedClient accepts this computer, and with AllInterfaces, its Wi-Fi or Ethernet network.
// Others, for example a VPN peer, never reach the proxy.
func (s *Server) isAllowedClient(address net.Addr) bool {
	clientIP := ipOf(address)
	return clientIP != nil && (clientIP.IsLoopback() || (s.localNetwork != nil && s.localNetwork.Contains(clientIP)))
}

// findLocalNetwork returns this computer's private IPv4 address on Wi-Fi or Ethernet, with its
// network. A phone on the same network can reach it; a VPN or virtual interface address it cannot.
func findLocalNetwork() (*net.IPNet, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	for _, networkInterface := range interfaces {
		if networkInterface.Flags&net.FlagUp == 0 || !isWiFiOrEthernet(networkInterface.Name) {
			continue
		}
		addresses, err := networkInterface.Addrs()
		if err != nil {
			continue // An interface that cannot list its addresses cannot be the one.
		}
		if network := firstPrivateIPv4(addresses); network != nil {
			return network, nil
		}
	}
	return nil, errors.New("no Wi-Fi or Ethernet connection to a local network")
}

// isWiFiOrEthernet tells Wi-Fi and Ethernet interfaces by name: en0 on macOS; eth0, enp3s0,
// wlan0, and wlp2s0 on Linux; "Wi-Fi" and "Ethernet" on Windows. VPN (utun, tun), bridge, and
// container interfaces have other names.
func isWiFiOrEthernet(name string) bool {
	name = strings.ToLower(name)
	for _, prefix := range []string{"en", "eth", "wl", "wi-fi"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// firstPrivateIPv4 returns the first private IPv4 address (10/8, 172.16/12, 192.168/16) with its
// network, or nil. Home and office networks use these.
func firstPrivateIPv4(addresses []net.Addr) *net.IPNet {
	for _, address := range addresses {
		network, isNetwork := address.(*net.IPNet)
		if isNetwork && network.IP.To4() != nil && network.IP.IsPrivate() {
			return network
		}
	}
	return nil
}

// clientKey marks the client's address in a request's context.
type clientKey struct{}

func withClient(ctx context.Context, address net.Addr) context.Context {
	return context.WithValue(ctx, clientKey{}, address)
}

// isLocalClient is true for a request from this computer. A context without a client counts as
// remote, so a missing address can only refuse a dial, never allow one.
func isLocalClient(ctx context.Context) bool {
	address, _ := ctx.Value(clientKey{}).(net.Addr)
	clientIP := ipOf(address)
	return clientIP != nil && clientIP.IsLoopback()
}

func ipOf(address net.Addr) net.IP {
	switch address := address.(type) {
	case *net.TCPAddr:
		return address.IP
	case *net.UDPAddr:
		return address.IP
	}
	return nil
}

// recordClient lets every SOCKS5 request through and adds the client's address to its context,
// which the SOCKS5 library passes to shapedDial.
type recordClient struct{}

func (recordClient) Allow(ctx context.Context, request *socks5.Request) (context.Context, bool) {
	return withClient(ctx, &net.TCPAddr{IP: request.RemoteAddr.IP, Port: request.RemoteAddr.Port}), true
}

// errLocalhostRefused is the answer to a device on the network that asks for this computer's localhost.
var errLocalhostRefused = errors.New("devices on the network cannot reach this computer's localhost through Train-Gap")

// refuseLoopback keeps services that listen only on this computer's localhost (a database, a dev
// server) away from devices on the network. It runs after the name lookup, so a name that
// resolves to 127.0.0.1 is refused too.
func refuseLoopback(network, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if isLocalhost(net.ParseIP(host)) {
		return errLocalhostRefused
	}
	return nil
}

// isLocalhost is true for an address that reaches this computer itself: loopback (127.0.0.0/8,
// ::1, and IPv4-mapped forms), unspecified (0.0.0.0, ::), or none at all, which a dial sends to
// this computer too ("udp" to ":53").
func isLocalhost(ip net.IP) bool {
	return len(ip) == 0 || ip.IsLoopback() || ip.IsUnspecified()
}

// shapedConn is the proxy's connection to the destination. Like TCP through a tunnel, data stalls
// while there is no service and continues when it returns; nothing is dropped.
//
// Downloads go through a delay line: readAhead reads from the destination and queues each chunk
// with the time it is due, and Read hands the chunks out when due, at most at the condition's
// download speed. Chunks do not wait behind each other, so the delay does not limit the speed, as
// on a real link. Uploads wait the delay once per chunk. ponytail: that slows large uploads more
// than a real link would; the recordings measure no upload speed. Pipeline Write the same way if
// uploads matter (Close must then flush the line).
type shapedConn struct {
	net.Conn
	currentCondition func() sim.Condition
	downloadLimit    *rateLimit
	stats            *Stats
	record           *connectionRecord
	closed           chan struct{} // Closed by Close, so a stalled read or write gives up.
	closeOnce        sync.Once

	arriving       chan arrivingChunk // From readAhead to Read.
	startReadAhead sync.Once
	current        arrivingChunk // The chunk that Read is handing out. Only Read uses it.
	offset         int           // How much of current Read has handed out.
	readErr        error         // The destination's end or error, for after the last data.
}

// chunkSize is how much one read from the destination takes, as io.Copy's buffer.
const chunkSize = 32 * 1024

// chunksInFlight bounds the data that one connection holds on its way to the client: 4 MB. A
// full line stops readAhead, and TCP slows the sender, so one connection runs at most 4 MB per
// delay: 32 Mbit/s at a 1 s delay, far more at the usual 20-80 ms. The README says so.
const chunksInFlight = 128

// chunkPool keeps the chunk buffers, so that a download does not allocate one per chunk.
var chunkPool = sync.Pool{New: func() any {
	buffer := make([]byte, chunkSize)
	return &buffer
}}

// The shared download limit holds at most this much time's worth of data ready to go, so data
// arrives steadily, as on a slow link, not in 32 kB bursts.
const limitedReadDuration = 100 * time.Millisecond

// A limited read that finds nothing ready asks again after this long, with the current speed.
const limitPollInterval = 10 * time.Millisecond

// arrivingChunk is data from the destination that reaches the client at due.
type arrivingChunk struct {
	buffer *[]byte // From chunkPool. Nil for a chunk that carries only err.
	size   int
	due    time.Time
	err    error // From the read that brought the chunk; the client gets it after the data.
}

// Read returns data from the destination once it is due: the delay after it reached the proxy,
// with service, and within the download speed. Every read checks for service, so the rest of a
// chunk waits out a blackout that starts while the chunk is handed out.
//
// No caller sets a read deadline on this connection (http.Transport, go-socks5, serveConnect).
// A deadline would end readAhead with its timeout error for good.
func (c *shapedConn) Read(b []byte) (int, error) {
	c.startReadAhead.Do(func() { go c.readAhead() })
	for c.current.buffer == nil {
		if c.readErr != nil {
			return 0, c.readErr
		}
		if err := c.receiveChunk(); err != nil {
			return 0, err
		}
	}
	var size int
	for {
		if err := waitForService(c.closed, c.currentCondition, c.record); err != nil {
			return 0, err
		}
		size = min(len(b), c.current.size-c.offset)
		bytesPerSecond := c.currentCondition().DownloadBytesPerSecond
		if bytesPerSecond <= 0 {
			break
		}
		if granted := c.downloadLimit.take(size, bytesPerSecond); granted > 0 {
			size = granted
			break
		}
		if err := sleepWithCancel(c.closed, limitPollInterval); err != nil {
			return 0, err
		}
	}
	copy(b, (*c.current.buffer)[c.offset:c.offset+size])
	c.offset += size
	if c.offset == c.current.size {
		chunkPool.Put(c.current.buffer)
		c.current = arrivingChunk{}
	}
	atomic.AddInt64(&c.stats.BytesRecv, int64(size))
	c.record.bytesReceived.Add(int64(size))
	return size, nil
}

// receiveChunk takes the next chunk and waits until it is due. Read then waits for service.
func (c *shapedConn) receiveChunk() error {
	var chunk arrivingChunk
	select {
	case chunk = <-c.arriving:
	case <-c.closed:
		return errConnectionClosed
	}
	if chunk.err != nil {
		c.readErr = chunk.err
	}
	if chunk.buffer == nil {
		return nil
	}
	if err := sleepWithCancel(c.closed, time.Until(chunk.due)); err != nil {
		chunkPool.Put(chunk.buffer)
		return err
	}
	c.current, c.offset = chunk, 0
	return nil
}

// readAhead reads from the destination and queues each chunk with the time it is due at the
// client. It ends after the destination's end or error, or at Close. Without service it holds the
// chunk it has and reads no more, so TCP holds the sender back, as in a tunnel; and only a
// connection with data waiting shows as waiting in the request log, not an idle one.
func (c *shapedConn) readAhead() {
	for {
		buffer := chunkPool.Get().(*[]byte)
		size, err := c.Conn.Read(*buffer)
		if size == 0 {
			chunkPool.Put(buffer)
			buffer = nil
			if err == nil {
				continue // An empty read carries nothing.
			}
		}
		if buffer != nil {
			if waitErr := waitForService(c.closed, c.currentCondition, c.record); waitErr != nil {
				chunkPool.Put(buffer)
				return // Closed.
			}
		}
		chunk := arrivingChunk{buffer: buffer, size: size, due: time.Now().Add(c.currentCondition().Latency), err: err}
		select {
		case c.arriving <- chunk:
		case <-c.closed:
			if chunk.buffer != nil {
				chunkPool.Put(chunk.buffer)
			}
			return
		}
		if err != nil {
			return
		}
	}
}

// rateLimit paces the downloads of all connections together at the condition's download speed,
// as the phone's one radio link does. It is an allowance that refills at the current speed and
// holds at most limitedReadDuration's worth. Nothing is booked ahead: a read that is closed while
// it waits leaves nothing behind, and a new speed counts from the next refill.
type rateLimit struct {
	mu         sync.Mutex
	readyBytes float64
	refilledAt time.Time // Zero before the first use: a new limit starts empty.
}

// take returns how many of up to size bytes may go now, and counts them as sent. 0 means none
// yet: ask again later. The lock covers only the arithmetic.
func (limit *rateLimit) take(size int, bytesPerSecond int64) int {
	limit.mu.Lock()
	defer limit.mu.Unlock()
	now := time.Now()
	if !limit.refilledAt.IsZero() {
		mostReady := float64(bytesPerSecond) * limitedReadDuration.Seconds()
		limit.readyBytes = min(limit.readyBytes+now.Sub(limit.refilledAt).Seconds()*float64(bytesPerSecond), mostReady)
	}
	limit.refilledAt = now
	granted := min(size, int(limit.readyBytes))
	limit.readyBytes -= float64(granted)
	return granted
}

// Write sends data to the destination once there is service, after the delay.
func (c *shapedConn) Write(b []byte) (int, error) {
	if err := c.delay(); err != nil {
		return 0, err
	}
	n, err := c.Conn.Write(b)
	atomic.AddInt64(&c.stats.BytesSent, int64(n))
	c.record.bytesSent.Add(int64(n))
	return n, err
}

// Close also releases any read or write that is waiting for service.
func (c *shapedConn) Close() error {
	c.closeOnce.Do(func() {
		close(c.closed)
		c.record.close()
	})
	return c.Conn.Close()
}

// delay waits for service, then for the latency. Write uses it.
func (c *shapedConn) delay() error {
	if err := waitForService(c.closed, c.currentCondition, c.record); err != nil {
		return err
	}
	return sleepWithCancel(c.closed, c.currentCondition().Latency)
}

// peekedConn is a client connection whose first bytes were read to choose the protocol.
// Reads come from the buffer first.
type peekedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (conn *peekedConn) Read(b []byte) (int, error) {
	return conn.reader.Read(b)
}

// CloseWrite passes the end of the destination's stream on to the client. go-socks5 calls it when
// the destination closes; without it, a client that reads until the end (a body without
// Content-Length) waits for its own timeout.
func (conn *peekedConn) CloseWrite() error {
	return closeWrite(conn.Conn)
}

// CloseWrite passes the end of the client's stream on to the destination, after the data that
// Write already sent.
func (c *shapedConn) CloseWrite() error {
	return closeWrite(c.Conn)
}

// closeWrite ends the sending side of conn, if it can (a TCP connection can).
func closeWrite(conn net.Conn) error {
	halfCloser, ok := conn.(interface{ CloseWrite() error })
	if !ok {
		return nil // The connection cannot half-close; it ends when both sides close.
	}
	return halfCloser.CloseWrite()
}

// connectionQueue is a net.Listener for connections that are already accepted. The HTTP server
// takes the connections that start with an HTTP request from it.
type connectionQueue struct {
	connections chan net.Conn
	closed      chan struct{}
	closeOnce   sync.Once
	address     net.Addr
}

func (queue *connectionQueue) Accept() (net.Conn, error) {
	select {
	case conn := <-queue.connections:
		return conn, nil
	case <-queue.closed:
		return nil, net.ErrClosed
	}
}

func (queue *connectionQueue) Close() error {
	queue.closeOnce.Do(func() { close(queue.closed) })
	return nil
}

func (queue *connectionQueue) Addr() net.Addr {
	return queue.address
}

// errConnectionClosed ends a wait when the connection closes.
var errConnectionClosed = errors.New("connection closed while waiting for service")

// waitForService returns when the condition is connected, or an error when cancel closes first.
// The record counts the wait as a stall.
func waitForService(cancel <-chan struct{}, currentCondition func() sim.Condition, record *connectionRecord) error {
	if currentCondition().IsConnected {
		return nil
	}
	record.startWaiting()
	defer record.stopWaiting()
	for !currentCondition().IsConnected {
		if err := sleepWithCancel(cancel, blackoutPollInterval); err != nil {
			return err
		}
	}
	return nil
}

func sleepWithCancel(cancel <-chan struct{}, duration time.Duration) error {
	if duration <= 0 {
		return nil
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-cancel:
		return errConnectionClosed
	case <-timer.C:
		return nil
	}
}

// Connection is one connection to a destination, as the request log shows it. A UDP flow (one
// client's datagrams through a relay) is a connection too.
type Connection struct {
	Destination   string    // host:port, as the client asked for it; "udp host:port" for a UDP flow.
	OpenedAt      time.Time // When the client asked for the connection.
	IsConnected   bool      // The dial finished. False while it waits for service, or after it failed.
	HasFailed     bool      // The dial failed, or the client gave up while it waited for service.
	IsClosed      bool
	IsWaiting     bool          // Waiting for service right now: the dial, or data held back.
	Stalled       time.Duration // Total time spent waiting for service, including now.
	BytesSent     int64
	BytesReceived int64
	// UDP only: datagrams lost to no service or a full queue. UDP does not stall; it drops.
	DroppedDatagrams int64
}

// connectionRecord is the live state behind a Connection. The byte counters change with every
// read and write, so they are atomic; the other fields change rarely and use mu.
type connectionRecord struct {
	destination      string
	openedAt         time.Time
	bytesSent        atomic.Int64
	bytesReceived    atomic.Int64
	droppedDatagrams atomic.Int64

	mu           sync.Mutex
	isConnected  bool
	hasFailed    bool
	isClosed     bool
	stalled      time.Duration // Finished waits only.
	waitingSince time.Time     // Zero when not waiting.
	waitCount    int           // Waits in progress; they can overlap.
}

func (record *connectionRecord) connect() {
	record.mu.Lock()
	defer record.mu.Unlock()
	record.isConnected = true
}

func (record *connectionRecord) fail() {
	record.mu.Lock()
	defer record.mu.Unlock()
	record.hasFailed = true
}

func (record *connectionRecord) close() {
	record.mu.Lock()
	defer record.mu.Unlock()
	record.isClosed = true
}

// startWaiting and stopWaiting bracket a wait for service. Waits can overlap (the download's read
// ahead, the data on its way, an upload), so the stall runs from the first start to the last stop.
func (record *connectionRecord) startWaiting() {
	record.mu.Lock()
	defer record.mu.Unlock()
	if record.waitCount == 0 {
		record.waitingSince = time.Now()
	}
	record.waitCount++
}

func (record *connectionRecord) stopWaiting() {
	record.mu.Lock()
	defer record.mu.Unlock()
	record.waitCount--
	if record.waitCount == 0 {
		record.stalled += time.Since(record.waitingSince)
		record.waitingSince = time.Time{}
	}
}

func (record *connectionRecord) snapshot(now time.Time) Connection {
	record.mu.Lock()
	defer record.mu.Unlock()
	connection := Connection{
		Destination:   record.destination,
		OpenedAt:      record.openedAt,
		IsConnected:   record.isConnected,
		HasFailed:     record.hasFailed,
		IsClosed:      record.isClosed,
		IsWaiting:     !record.waitingSince.IsZero(),
		Stalled:       record.stalled,
		BytesSent:     record.bytesSent.Load(),
		BytesReceived: record.bytesReceived.Load(),

		DroppedDatagrams: record.droppedDatagrams.Load(),
	}
	if connection.IsWaiting {
		connection.Stalled += now.Sub(record.waitingSince)
	}
	return connection
}
