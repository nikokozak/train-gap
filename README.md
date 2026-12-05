# Train-Gap

Train-Gap is a local proxy that replays real NYC subway rides. Each ride was recorded on a phone: the cell service and the delay in every second. In each second that the phone had no service, your app's connections stall. When service comes back, they continue.

The gaps are long. On the six rides recorded so far (one phone, on T-Mobile's network), the phone's once-a-second HTTPS check failed for 42% to 74% of each ride. The longest gap lasted 2 minutes 56 seconds.

Use it to see what your app does on a commute: spinners that never end, retries that pile up, timeouts that are too short or too long, offline queues that never flush.

![A 3 train ride. In the tunnel, new connections wait for service; at the next station they finish.](docs/demo.gif)

## Install

```bash
brew install nikokozak/tap/train-gap
```

Or download a binary for macOS, Linux, or Windows from [Releases](https://github.com/nikokozak/train-gap/releases), or build it with Go 1.25 or later:

```bash
go install github.com/nikokozak/train-gap@latest
```

Each way gives one binary with the rides built in. If you download a binary, check it against the release's `checksums.txt` (`shasum -a 256 -c checksums.txt --ignore-missing`). On macOS, a binary that a browser downloaded does not start until you run `xattr -d com.apple.quarantine train-gap`; Homebrew and `go install` do not need this.

## Use

**Watch a ride.** Start the terminal view with sample traffic:

```bash
train-gap --demo --speed 4     # a random ride at 4 times real speed
```

With `--demo`, Train-Gap sends a request through the proxy every second, to a small server on your computer, with a timeout of 10 real seconds, as an app would have. In a tunnel, the requests wait; in a tunnel that lasts longer than 10 real seconds, they fail. The view shows the train on a strip map, the signal, the delay the proxy adds, and each connection through the proxy, with the time it waited for service.

Keys: `tab` choose a ride, `space` pause, `n` next stop or run, `←` `→` speed, `r` real time, `q` quit.

To send your own traffic, start `train-gap` (a random ride; proxy on `localhost:1080`), and in another terminal:

```bash
curl -x http://localhost:1080 https://example.com
```

The port speaks HTTP (`http://localhost:1080`) and SOCKS5 (`socks5://localhost:1080`).

**Run a command on a ride.** `run` starts the proxy on a free port, points the command at it, and plays the ride while the command runs:

```bash
train-gap run --speed 4 -- npm test
train-gap run --line 3 -- python3 sync.py
```

`run` sets `HTTP_PROXY`, `HTTPS_PROXY`, and `ALL_PROXY` (both cases), and `NODE_USE_ENV_PROXY=1` so that Node's `fetch` uses them (Node 22.21+ or 24.5+). This covers curl, Go, Python (`requests`, `httpx`, `urllib`; `aiohttp` only with `trust_env=True`), Ruby, Node, Bun, Deno, pip, npm, and git. On stderr, it names the ride first, so that `--ride <name>` can play it again. Then it writes a line for each stop and each change of service, so you can match a failure in your output to the moment it happened. The exit code is the command's exit code. If the command made no connection through the proxy, `run` says so: the command did not ride.

In CI, name the ride, so that each run plays the same one:

```bash
train-gap run --ride 3-hoyt-st-to-nostrand-av-2026-10-00b4 --speed 4 -- npm test
```

`--speed` makes the gaps shorter too: at 4, a 60-second gap lasts 15 seconds. To test your timeouts against gaps of their real length, use `--speed 1`.

**Choose a ride.** Without flags, Train-Gap picks a random ride. `train-gap rides` lists them.

```bash
train-gap --line 3                       # a random ride on the 3
train-gap --ride <name>                  # a ride from `train-gap rides`
train-gap --ride session.ndjson          # your own recording from the iPhone recorder
```

**Relay UDP.** Clients send UDP straight to the destination, not through a proxy. `--udp PORT=HOST:PORT` opens a UDP port on localhost that relays to one destination through the ride. Point your client at that port:

```bash
train-gap --udp 8053=1.1.1.1:53
dig @127.0.0.1 -p 8053 example.com                    # DNS

train-gap --udp 4433=example.com:443
"$(brew --prefix curl)/bin/curl" --http3-only --connect-to example.com:443:127.0.0.1:4433 https://example.com
```

The curl that comes with macOS has no HTTP/3; Homebrew's does (`brew install curl`). Use this for HTTP/3 (QUIC), games, voice, and your own UDP protocols: any client where you can set the server address. `--udp` can be given more than once. With `run`, give curl `--noproxy '*'`: curl does not send HTTP/3 through a proxy.

Flags for both modes: `--line`, `--ride`, `--speed` (0.1 to 10, 1 is real time), `--manual` (start paused), `--port`, `--udp`, `--lan` (also accept devices on your network; see "A phone app" below).

## Connect your app

Train-Gap is a proxy on `localhost:1080`, for HTTP and SOCKS5 on the same port. Your app rides when its traffic goes through that port; the code of the app does not change. Send only the client through it: the part that would be on the train. Your backend's own calls to other services do not go through a tunnel.

**A command-line app, a client library, or its tests.** Most tools and HTTP libraries read the proxy variables when they start. `run` sets them for the command and for each process that it starts. To put a long-running client on the ride while the terminal view is open, set them yourself:

```bash
train-gap run -- <your command or test suite>
NODE_USE_ENV_PROXY=1 HTTPS_PROXY=http://localhost:1080 HTTP_PROXY=http://localhost:1080 <your client>
```

Node's built-in `fetch` reads the variables only with `NODE_USE_ENV_PROXY=1` (Node 22.21+ or 24.5+). If a client ignores the variables, give it the proxy URL in its proxy option. Almost every HTTP client has one. Use `http://localhost:1080`, or `socks5://localhost:1080` for a client that only speaks SOCKS.

**A web app.** Open a separate browser profile that uses the proxy. For Chrome:

```bash
open -na "Google Chrome" --args --user-data-dir="$(mktemp -d)" \
  --proxy-server=http://localhost:1080 --proxy-bypass-list="<-loopback>"
```

Chrome does not send `localhost` through a proxy unless the bypass list has `<-loopback>`. Without it, a dev server on your machine, and the API calls to it, skip the ride. The separate profile keeps your other tabs off the ride.

**A phone app.** Start Train-Gap with `--lan`, so that a phone on the same Wi-Fi network can use it. The terminal view shows the address, for example `http://192.168.1.23:1080`. On the phone, set the Wi-Fi network's proxy to that address and port: on iOS, Settings → Wi-Fi → ⓘ → Configure Proxy → Manual; on Android, the Wi-Fi network's settings → Proxy → Manual. Apps that use the platform's HTTP stack (URLSession on iOS, OkHttp on Android) then ride. Flutter's `HttpClient` does not use the system proxy; set it with `findProxy`.

With `--lan`, Train-Gap accepts devices on the same Wi-Fi or Ethernet network, over IPv4. Through it, they can reach anything your computer can, including a VPN, but not your computer's localhost. Use it on a network that you trust. If the macOS firewall is on, allow train-gap to accept incoming connections. Guest networks that keep devices apart block the phone. Train-Gap uses the first Wi-Fi or Ethernet connection that it finds; if your computer is on two networks, or shares its connection with Internet Sharing, the phone can be on the other one, so turn that connection off.

Simulators and emulators run on your computer, so they need no `--lan`. The iOS Simulator uses the Mac's proxy settings: set the web proxy and the secure web proxy to `127.0.0.1:1080` in System Settings → Network → Details → Proxies. This puts the Mac's other apps on the ride too, so turn it off after. A VPN app can put its own settings in place of these: if `scutil --proxy` does not show `HTTPSProxy : 127.0.0.1`, the Simulator does not ride. Start the Android emulator with `-http-proxy http://127.0.0.1:1080`.

**UDP.** A proxy carries TCP only. For HTTP/3, games, or voice, point the app's server address at a `--udp` port (see "Relay UDP" above).

**Check it.** The terminal view lists each connection through the proxy. If a request of your app is not in the list, it does not ride. The list shows connections, not requests: HTTPS is encrypted, and a client that keeps its connections open, as Node does, sends many requests on one. Usual causes: the client never proxies `localhost` (Go's and Ruby's HTTP clients, and Chrome without `<-loopback>`), or the host is in `NO_PROXY`. For Go and Ruby, give the client the proxy in code (in Go, `Transport.Proxy = http.ProxyURL(proxyURL)`): then `localhost` rides too.

## How it works

A ride is a list of station stops and runs between stations, with one measurement for each second: either no service (the phone's HTTPS probe failed: an error, or no data for 4 seconds), or the delay that the proxy adds in each direction (half the round trip that the phone measured). From 500 ms of delay, the view and `run` call the signal weak. Train-Gap plays the ride there and back, and then again. For the way back, it uses a recorded ride in the other direction between the same stations; if there is none, it plays the ride backward.

Without service, TCP connections do not fail and lose no data. Reads, writes, and new connections wait until service comes back, as TCP does in a tunnel. DNS lookups that the proxy does (for HTTP clients, and SOCKS5 clients that send host names) wait too. Your app's own timeouts decide what fails.

HTTPS stays encrypted. Train-Gap passes it through (HTTP CONNECT or SOCKS5) and does not read it, so there is no certificate to install.

Each chunk of data arrives the delay late, but chunks do not wait behind each other, so the delay alone hardly slows a download. One connection holds up to 4 MB on its way, so its limit is 4 MB per delay: 32 Mbit/s at a 1-second delay, far more at the usual 20 to 80 ms.

Rides recorded with the current recorder also measured the download speed: a download of up to 2 MB every 10 seconds, with 2 seconds for the data after the response. Where the phone was slower than 8 Mbit/s, the proxy limits the downloads of all connections together to the measured speed, as the phone has one radio link. They also measured UDP loss: five STUN requests a second.

UDP does not resend, so the relay drops each datagram that meets no service, as the phone would. With service, each datagram waits the delay once in each direction, in order, and the relay drops the share that the ride lost in that second.

## Rides

The rides are in [`rides/`](rides/), one small JSON file each. There are few so far: the 3 (Hoyt St and Nostrand Av, both ways), the 4 (Franklin Av to 14 St-Union Sq), the A (Hoyt-Schermerhorn Sts to 42 St), and the F (York St to 42 St, and 34 St to Carroll St). The two rides from November 2026, on the 4 and the F to Carroll St, also measured the download speed and UDP loss. More come as they are recorded. They are recorded with [Train-Gap Recorder](https://github.com/nikokozak/train-gap-recorder), an iPhone app; [docs/recordings.md](docs/recordings.md) explains how a recording becomes a ride. A ride file keeps the line, the stations, the month, the carrier, and the measurements. It leaves out the day and time, your device, and your location.

## Compared with other tools

- **Toxiproxy** injects faults that you configure, for one upstream at a time. Train-Gap is a forward proxy for all the traffic that an app sends through it, and the faults come from a real ride.
- **Network Link Conditioner** (macOS) and **tc netem** (Linux) apply the settings that you give them, usually to the whole machine. To replay a ride with them, you would write the timeline and change the settings every second yourself. Train-Gap has the recorded rides, affects only the traffic that you send to it, and changes no system settings.
- **Chrome DevTools** throttling applies a fixed profile, or offline, to one browser tab. Train-Gap works for any client that uses a proxy, and the conditions change through the ride.

## Limits

- Only lines and stations that someone recorded.
- Each ride is one trip on one phone and one carrier. Service changes with the carrier, the time of day, and the train.
- Most rides have no tap at each stop, so the station names come from the train's motion and can be one stop off. The service in each second comes from the phone's checks.
- After a tunnel, a real network can do more than continue: the carrier can drop idle connections, or the phone can get a new IP address. Train-Gap does not reset connections when service returns.
- Download speed and UDP loss: only rides recorded with the current recorder have them. Older rides have the delay and service only, so downloads run at your connection's speed (up to the limit above) and UDP has no loss between tunnels. Speeds over 8 Mbit/s are not limited: the probe cannot tell them apart. To test a slow link, use Network Link Conditioner or tc together with Train-Gap.
- Your app reaches the proxy at once, so a new connection in a tunnel does not fail to connect; it waits for the proxy's answer. curl still reports a connect timeout, but Python `requests` raises `ReadTimeout`, not `ConnectTimeout`. Retry rules that treat the two differently (urllib3 retries a failed connect for any method, a failed read not for POST) act differently than on a train.
- Upload speed is not measured. Each chunk of an upload waits the delay before it is sent, which slows a large upload more than a real link would.
- UDP goes around Train-Gap unless you relay it with `--udp`, one destination per port. Without the relay, an app that uses UDP (HTTP/3, WebRTC calls, games) has full service in every tunnel. WebRTC chooses its peer addresses itself, so `--udp` cannot relay a call.
- Only clients that use a proxy. Go's and Ruby's HTTP clients do not proxy `localhost` unless the proxy is set in code, and most clients skip hosts in `NO_PROXY`.

## License

MIT. See [LICENSE](LICENSE).
