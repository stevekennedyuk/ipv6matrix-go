package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/miekg/dns"
	"github.com/stevekennedyuk/ipv6matrix-go/internal/crawler"
)

func TestCLIWorkflowWithLocalDNSAndOfflineReexport(t *testing.T) {
	packet, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	ready := make(chan struct{})
	server := &dns.Server{PacketConn: packet, NotifyStartedFunc: func() { close(ready) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		calls.Add(1)
		answer := new(dns.Msg)
		answer.SetReply(q)
		if q.Question[0].Qtype == dns.TypeA {
			answer.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.ParseIP("127.0.0.1")}}
		}
		w.WriteMsg(answer)
	})}
	go server.ActivateAndServe()
	<-ready
	t.Cleanup(func() { server.Shutdown() })
	root := t.TempDir()
	config := crawler.Defaults()
	config.Features = []string{"WWW"}
	config.Metrics = []string{}
	config.Blacklist = ""
	config.PrefixFile = ""
	config.WWWPrefixes = []string{"www"}
	config.DNSServers = []string{packet.LocalAddr().String()}
	config.InputDir = filepath.Join(root, "domains")
	config.OutputDir = filepath.Join(root, "crawls")
	config.StateDB = filepath.Join(root, "state.db")
	if err = os.Mkdir(config.InputDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(config.InputDir, "fixture.txt"), []byte("fixture.example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "config.json")
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = run(context.Background(), path, false, false); err != nil {
		t.Fatal(err)
	}
	requests := calls.Load()
	if requests != 2 {
		t.Fatalf("expected A/AAAA queries, got %d", requests)
	}
	if err = run(context.Background(), path, false, false); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != requests {
		t.Fatal("resume repeated DNS lookups")
	}
	files, err := filepath.Glob(filepath.Join(config.OutputDir, "example", "*", "WWW_example.log"))
	if err != nil || len(files) != 1 {
		t.Fatalf("missing CSV: %v %v", files, err)
	}
	f, err := os.Open(files[0])
	if err != nil {
		t.Fatal(err)
	}
	records, err := csv.NewReader(f).ReadAll()
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0][3] != "127.0.0.1" || records[0][4] != "n/a" {
		t.Fatalf("unexpected output %v", records)
	}
	if err = os.RemoveAll(config.InputDir); err != nil {
		t.Fatal(err)
	}
	server.Shutdown()
	if err = run(context.Background(), path, true, false); err != nil {
		t.Fatal("offline re-export failed:", err)
	}
}
