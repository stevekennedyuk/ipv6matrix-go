package crawler

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestDNSUDPTruncationTCPFallbackAliasesAndErrors(t *testing.T) {
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenPacket("udp", tcp.Addr().String())
	if err != nil {
		tcp.Close()
		t.Fatal(err)
	}
	handler := dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		answer := new(dns.Msg)
		answer.SetReply(q)
		name := q.Question[0].Name
		switch name {
		case "negative.example.":
			answer.Rcode = dns.RcodeNameError
		case "failure.example.":
			answer.Rcode = dns.RcodeServerFailure
		case "alias.example.":
			answer.Answer = []dns.RR{&dns.CNAME{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 60}, Target: "target.example."}}
		default:
			if _, ok := w.RemoteAddr().(*net.UDPAddr); ok {
				answer.Truncated = true
			} else {
				answer.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.ParseIP("192.0.2.1")}}
			}
		}
		if err := w.WriteMsg(answer); err != nil {
			t.Log(err)
		}
	})
	servers := []*dns.Server{{Listener: tcp, Handler: handler}, {PacketConn: udp, Handler: handler}}
	for _, server := range servers {
		ready := make(chan struct{})
		server.NotifyStartedFunc = func() { close(ready) }
		go func(s *dns.Server) {
			if err := s.ActivateAndServe(); err != nil {
				t.Log(err)
			}
		}(server)
		<-ready
		t.Cleanup(func() { server.Shutdown() })
	}
	resolver := &DNSResolver{Servers: []string{tcp.Addr().String()}, Timeout: time.Second, Attempts: 1}
	records, err := resolver.Lookup(context.Background(), "alias.example", dns.TypeA)
	if err != nil || len(records) != 1 || records[0].(*dns.A).A.String() != "192.0.2.1" {
		t.Fatalf("DNS alias/TCP fallback failed: %v %v", records, err)
	}
	records, err = resolver.Lookup(context.Background(), "negative.example", dns.TypeA)
	if err != nil || len(records) != 0 {
		t.Fatal("NXDOMAIN was not a definitive absence")
	}
	if _, err = resolver.Lookup(context.Background(), "failure.example", dns.TypeA); err == nil {
		t.Fatal("SERVFAIL was treated as absent")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = resolver.Lookup(ctx, "target.example", dns.TypeA); !errors.Is(err, context.Canceled) {
		t.Fatal("DNS cancellation lost")
	}
}

func TestTCPReachabilityAndCancellation(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	defer listener.Close()
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		conn, e := listener.Accept()
		if e == nil {
			conn.Close()
		}
	}()
	reachable, err := tcpReachable(context.Background(), address, time.Second)
	if err != nil || !reachable {
		t.Fatal("TCP success not recorded", err)
	}
	<-accepted
	listener.Close()
	reachable, err = tcpReachable(context.Background(), address, time.Second)
	if err != nil || reachable {
		t.Fatal("refused connection not recorded as unreachable", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = tcpReachable(ctx, address, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatal("TCP cancellation lost")
	}
}

func selfSignedCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"fixture.invalid"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		t.Fatal(err)
	}
	return certificate
}

func TestSMTPAndSTARTTLSNegotiation(t *testing.T) {
	for _, enable := range []bool{false, true} {
		t.Run(fmt.Sprint(enable), func(t *testing.T) {
			certificate := selfSignedCertificate(t)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			done := make(chan error, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					done <- err
					return
				}
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(3 * time.Second))
				reader := bufio.NewReader(conn)
				if _, err = fmt.Fprint(conn, "220 fixture ESMTP\r\n"); err != nil {
					done <- err
					return
				}
				line, err := reader.ReadString('\n')
				if err != nil || !strings.HasPrefix(line, "EHLO ") {
					done <- fmt.Errorf("EHLO: %q %v", line, err)
					return
				}
				fmt.Fprint(conn, "250-fixture\r\n250 STARTTLS\r\n")
				if !enable {
					done <- nil
					return
				}
				line, err = reader.ReadString('\n')
				if err != nil || strings.TrimSpace(line) != "STARTTLS" {
					done <- fmt.Errorf("STARTTLS: %q %v", line, err)
					return
				}
				fmt.Fprint(conn, "220 ready for TLS\r\n")
				secured := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
				if err = secured.Handshake(); err != nil {
					done <- err
					return
				}
				line, err = bufio.NewReader(secured).ReadString('\n')
				if err != nil || !strings.HasPrefix(line, "EHLO ") {
					done <- fmt.Errorf("TLS EHLO: %q %v", line, err)
					return
				}
				_, err = fmt.Fprint(secured, "250 fixture\r\n")
				done <- err
			}()
			reachable, tlsOK, err := smtpReachable(context.Background(), listener.Addr().String(), enable, 2*time.Second)
			if err != nil || !reachable || tlsOK != enable {
				t.Fatalf("SMTP result: %v %v %v", reachable, tlsOK, err)
			}
			if err = <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStateLockIsExclusiveAndReleased(t *testing.T) {
	path := t.TempDir() + "/state.db"
	first, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := OpenStore(path); err == nil {
		second.Close()
		first.Close()
		t.Fatal("second process was allowed to share state")
	}
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := OpenStore(path)
	if err != nil {
		t.Fatal("lock was not released:", err)
	}
	second.Close()
}
