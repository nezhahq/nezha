package webhook

import (
	"bytes"
	"context"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/libdns/libdns"
	"github.com/miekg/dns"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/ddns"
)

// webhookStub answers each webhook request with the next status code of
// codes, repeating the last one once they run out.
type webhookStub struct {
	mu       sync.Mutex
	codes    []int
	requests int
}

func (s *webhookStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	code := s.codes[min(s.requests, len(s.codes)-1)]
	s.requests++
	s.mu.Unlock()
	w.WriteHeader(code)
	_, _ = w.Write([]byte("stub response"))
}

func (s *webhookStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// useWebhookStub sends every webhook request to a local stub. The restricted
// client refuses loopback targets on purpose, so the test swaps it for one
// that dials the stub whatever the URL says.
func useWebhookStub(t *testing.T, codes ...int) *webhookStub {
	t.Helper()
	stub := &webhookStub{codes: codes}
	server := httptest.NewServer(stub)
	t.Cleanup(server.Close)

	original := newRestrictedHTTPClient
	t.Cleanup(func() { newRestrictedHTTPClient = original })
	newRestrictedHTTPClient = func(string, bool) (*http.Client, error) {
		dialer := &net.Dialer{}
		return &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return dialer.DialContext(ctx, network, server.Listener.Addr().String())
				},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}, nil
	}
	return stub
}

func stubProfile() *model.DDNSProfile {
	return &model.DDNSProfile{
		AccessID:      "stored-id",
		AccessSecret:  "stored-secret",
		WebhookURL:    "http://198.51.100.7/stub-path?token=#access_secret#&ip=#ip#",
		WebhookMethod: methodGET,
	}
}

func TestSetRecordsFailsOnNon2xxStatus(t *testing.T) {
	recs := []libdns.Record{libdns.Address{Name: "home", IP: netip.MustParseAddr("192.0.2.1")}}

	cases := []struct {
		code    int
		success bool
	}{
		{http.StatusOK, true},
		{http.StatusCreated, true},
		{http.StatusNoContent, true},
		{http.StatusFound, false}, // redirects are not followed, so nothing was updated
		{http.StatusBadRequest, false},
		{http.StatusUnauthorized, false},
		{http.StatusNotFound, false},
		{http.StatusTooManyRequests, false},
		{http.StatusInternalServerError, false},
		{http.StatusBadGateway, false},
	}

	for _, c := range cases {
		t.Run(http.StatusText(c.code), func(t *testing.T) {
			stub := useWebhookStub(t, c.code)
			provider := &Provider{DDNSProfile: stubProfile()}

			_, err := provider.SetRecords(context.Background(), "example.com.", recs)
			if stub.count() != 1 {
				t.Fatalf("expected one request, got %d", stub.count())
			}
			if c.success {
				if err != nil {
					t.Fatalf("expected %d to succeed, got %v", c.code, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected %d to fail", c.code)
			}
			expect := "failed to update a domain: home.example.com. Cause by: unexpected HTTP status code " + strconv.Itoa(c.code)
			if err.Error() != expect {
				t.Fatalf("expected %q, got %q", expect, err)
			}
			// Neither the stored secret, the URL nor the peer's response text
			// may reach the log.
			for _, leak := range []string{"stored-secret", "198.51.100.7", "stub-path", "stub response", http.StatusText(c.code)} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("error discloses %q: %v", leak, err)
				}
			}
		})
	}
}

// startSOAServer answers every SOA query with the queried name, so that
// UpdateDomain splits the domain without real DNS.
func startSOAServer(t *testing.T) string {
	t.Helper()
	handler := dns.NewServeMux()
	handler.HandleFunc(".", func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Authoritative = true
		if len(r.Question) > 0 {
			m.Answer = append(m.Answer, &dns.SOA{
				Hdr:    dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 300},
				Ns:     "ns.example.com.",
				Mbox:   "admin.example.com.",
				Serial: 1,
			})
		}
		_ = w.WriteMsg(m)
	})

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	server := &dns.Server{PacketConn: pc, Net: "udp", Handler: handler}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() {
		_ = server.Shutdown()
		pc.Close()
	})
	return pc.LocalAddr().String()
}

// A non-2xx answer goes through the retries and the failure log of UpdateDomain
// like any other failed request; a 2xx answer ends the retries.
func TestUpdateDomainRetriesOnNon2xxStatus(t *testing.T) {
	dnsServer := startSOAServer(t)

	cases := []struct {
		name      string
		codes     []int
		requests  int
		failures  int
		succeeded bool
	}{
		{"2xx succeeds at once", []int{http.StatusNoContent}, 1, 0, true},
		{"5xx is retried until 2xx", []int{http.StatusServiceUnavailable, http.StatusOK}, 2, 1, true},
		{"4xx is retried up to the limit", []int{http.StatusUnauthorized}, 3, 3, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stub := useWebhookStub(t, c.codes...)

			var logged bytes.Buffer
			originalOutput := log.Writer()
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(originalOutput) })

			enableIPv4, enableIPv6 := true, false
			profile := stubProfile()
			profile.MaxRetries = 3
			profile.Domains = []string{"home.example.com"}
			profile.EnableIPv4 = &enableIPv4
			profile.EnableIPv6 = &enableIPv6
			provider := &ddns.Provider{
				DDNSProfile: profile,
				IPAddrs:     &model.IP{IPv4Addr: "192.0.2.1"},
				Setter:      &Provider{DDNSProfile: profile},
			}

			ctx := context.WithValue(context.Background(), ddns.DNSServerKey{}, []string{dnsServer})
			provider.UpdateDomain(ctx)

			if stub.count() != c.requests {
				t.Fatalf("expected %d requests, got %d", c.requests, stub.count())
			}
			out := logged.String()
			if got := strings.Count(out, "Failed to update IPv4 record of domain home.example.com"); got != c.failures {
				t.Fatalf("expected %d failure lines, got %d:\n%s", c.failures, got, out)
			}
			if c.failures > 0 && !strings.Contains(out, "unexpected HTTP status code "+strconv.Itoa(c.codes[0])) {
				t.Fatalf("failure log does not give the status code:\n%s", out)
			}
			if got := strings.Contains(out, "Update IPv4 record of domain home.example.com succeeded"); got != c.succeeded {
				t.Fatalf("expected succeeded=%v:\n%s", c.succeeded, out)
			}
		})
	}
}
