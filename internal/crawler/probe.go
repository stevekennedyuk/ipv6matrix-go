package crawler

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"net/smtp"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	probing "github.com/prometheus-community/pro-bing"
)

type NetworkMeasurer struct {
	Config   Config
	Resolver Resolver
	Geo      *GeoReader
}

func (p *NetworkMeasurer) Measure(ctx context.Context, ip string) (Measurement, error) {
	result := Measurement{IP: ip, Ping: Ping{Count: p.Config.PingCount}}
	var err error
	if p.Config.Has("reverse") {
		result.Reverse, err = reverseDNS(ctx, p.Resolver, ip)
		if err != nil {
			return result, err
		}
	}
	if p.Config.Has("ping") {
		result.Ping, err = pingAddress(ctx, ip, p.Config)
		if err != nil {
			return result, err
		}
	}
	for _, port := range []int{80, 443} {
		if p.Config.Has(fmt.Sprintf("tcp%d", port)) {
			reachable, e := tcpReachable(ctx, net.JoinHostPort(ip, strconv.Itoa(port)), time.Duration(p.Config.TimeoutSeconds)*time.Second)
			if e != nil {
				return result, e
			}
			if port == 80 {
				result.Port80 = reachable
			} else {
				result.Port443 = reachable
			}
		}
	}
	if p.Config.Has("tcp25") {
		result.Port25, result.StartTLS, err = smtpReachable(ctx, net.JoinHostPort(ip, "25"), p.Config.Has("tls"), time.Duration(p.Config.SMTPTimeoutSeconds)*time.Second)
		if err != nil {
			return result, err
		}
	}
	if p.Config.Has("path") {
		result.Trace, err = traceAddress(ctx, ip, p.Config, p.Resolver)
		if err != nil {
			return result, err
		}
	}
	if p.Geo != nil {
		result.Geo, err = p.Geo.Lookup(ip)
		if err != nil {
			return result, err
		}
	}
	return result, ctx.Err()
}

func tcpReachable(ctx context.Context, address string, timeout time.Duration) (bool, error) {
	conn, err := (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", address)
	if err != nil {
		return false, probeFailure(ctx, err)
	}
	conn.Close()
	return true, nil
}

func probeFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for _, fatal := range []error{syscall.EMFILE, syscall.ENFILE, syscall.EACCES, syscall.EPERM} {
		if errors.Is(err, fatal) {
			return fmt.Errorf("local probe resource failure: %w", err)
		}
	}
	return nil
}

func smtpReachable(ctx context.Context, address string, startTLS bool, timeout time.Duration) (bool, bool, error) {
	call, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := (&net.Dialer{Timeout: timeout}).DialContext(call, "tcp", address)
	if err != nil {
		return false, false, probeFailure(ctx, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(call, func() { conn.Close() })
	defer stop()
	if err = conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return false, false, err
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false, false, err
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return false, false, ctx.Err()
	}
	defer client.Close()
	if err = client.Hello("ipv6matrix.local"); err != nil {
		return false, false, ctx.Err()
	}
	secure := false
	if ok, _ := client.Extension("STARTTLS"); startTLS && ok {
		// This measures STARTTLS negotiation at an IP address, not certificate trust.
		secure = client.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}) == nil
	}
	return true, secure, ctx.Err()
}

func pingAddress(ctx context.Context, ip string, c Config) (Ping, error) {
	p, err := probing.NewPinger(ip)
	if err != nil {
		return Ping{}, err
	}
	p.SetPrivileged(true)
	p.Count = c.PingCount
	p.Interval = time.Duration(c.PingIntervalMS) * time.Millisecond
	p.Timeout = time.Duration(c.PingCount)*p.Interval + time.Duration(c.TimeoutSeconds)*time.Second
	if err = p.RunWithContext(ctx); err != nil {
		if errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) {
			return Ping{Count: p.Statistics().PacketsSent}, nil
		}
		return Ping{}, fmt.Errorf("ping %s (raw socket permissions may be required): %w", ip, err)
	}
	return pingStatistics(p.Statistics()), ctx.Err()
}
func pingStatistics(stats *probing.Statistics) Ping {
	result := Ping{Count: stats.PacketsSent}
	if stats.PacketsRecv == 0 {
		return result
	}
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	result.Min = number(ms(stats.MinRtt))
	result.Avg = number(ms(stats.AvgRtt))
	result.Max = number(ms(stats.MaxRtt))
	jitter := 0.0
	for i := 1; i < len(stats.Rtts); i++ {
		jitter += math.Abs(ms(stats.Rtts[i] - stats.Rtts[i-1]))
	}
	if len(stats.Rtts) > 1 {
		jitter /= float64(len(stats.Rtts) - 1)
	}
	result.Jitter = number(jitter)
	return result
}

func traceAddress(ctx context.Context, address string, c Config, resolver Resolver) (Trace, error) {
	ip, err := netip.ParseAddr(address)
	if err != nil {
		return Trace{}, err
	}
	call, cancel := context.WithTimeout(ctx, time.Duration(c.MaxTTL*(c.TimeoutSeconds+2)+5)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(call, c.MTRPacket)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return Trace{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Trace{}, err
	}
	if err = cmd.Start(); err != nil {
		return Trace{}, err
	}
	defer func() {
		stdin.Close()
		if cmd.Process != nil {
			cmd.Process.Kill()
		}
		cmd.Wait()
	}()
	return traceProtocol(call, stdin, stdout, ip, c, resolver)
}

func traceProtocol(ctx context.Context, writer io.Writer, reader io.Reader, ip netip.Addr, c Config, resolver Resolver) (Trace, error) {
	result := Trace{}
	scanner := bufio.NewScanner(reader)
	var path []string
	family, local := "ip-4", c.LocalIPv4
	if ip.Is6() {
		family, local = "ip-6", c.LocalIPv6
	}
	for ttl := 1; ttl <= c.MaxTTL; ttl++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		command := fmt.Sprintf("%d send-probe %s %s protocol icmp ttl %d timeout %d", ttl, family, ip, ttl, c.TimeoutSeconds)
		if local != "" {
			command += " local-" + family + " " + local
		}
		if _, err := fmt.Fprintln(writer, command); err != nil {
			return result, err
		}
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				return result, err
			}
			return result, fmt.Errorf("mtr-packet stopped before responding to probe %d", ttl)
		}
		tokens := strings.Fields(scanner.Text())
		if len(tokens) < 2 || tokens[0] != strconv.Itoa(ttl) || (len(tokens)-2)%2 != 0 {
			return result, fmt.Errorf("invalid mtr-packet response %q", scanner.Text())
		}
		status := tokens[1]
		responder := "no"
		for i := 2; i+1 < len(tokens); i += 2 {
			if tokens[i] == "ip-4" || tokens[i] == "ip-6" {
				if _, err := netip.ParseAddr(tokens[i+1]); err != nil {
					return result, err
				}
				responder = tokens[i+1]
			}
		}
		switch status {
		case "reply", "ttl-expired", "no-reply", "host-unreachable", "network-unreachable", "prohibited", "no-route":
		default:
			return result, fmt.Errorf("mtr-packet probe failed: %s", status)
		}
		if responder != "no" && c.Has("reverse") {
			name, err := reverseDNS(ctx, resolver, responder)
			if err != nil {
				return result, err
			}
			if name != "" {
				responder = name
			}
		}
		path = append(path, responder)
		if status == "reply" {
			result.Hops = integer(ttl)
			break
		}
		if status != "ttl-expired" && status != "no-reply" {
			break
		}
	}
	result.Path = strings.Join(path, " --> ")
	// The helper does not discover path MTU; leave it unknown rather than invent 1500.
	return result, nil
}
