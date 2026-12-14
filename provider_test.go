package traefik_upnp

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func configured() *Config {
	config := CreateConfig()
	config.ClientIP = "192.168.1.8"
	config.Gateway = "192.168.1.1"
	config.Rules = []string{"web:tcp:8443:443"}
	return config
}

func setup(test *testing.T, config *Config) *Provider {
	test.Helper()
	provider, err := New(context.Background(), config, "upnp")
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { provider.Stop() })
	return provider
}

func TestValidation(test *testing.T) {
	for _, spec := range []string{"", "web:tcp:8443:80", "web:tcp:65536:80", "web:xyz:12:120", "a:udp:10:0"} {
		config := configured()
		config.Rules = append(config.Rules, spec)
		if setup(test, config).Init() == nil {
			test.Fatalf("accepted rule %q", spec)
		}
	}
	for _, address := range []string{"https://192.168.1.1/root", "http://example.org", "http://8.8.8.8/root", "http://name@127.0.0.1"} {
		config := configured()
		config.Gateway = address
		if setup(test, config).Init() == nil {
			test.Fatalf("accepted gateway %q", address)
		}
	}
}

func TestClientAddress(test *testing.T) {
	config := CreateConfig()
	config.Gateway = "http://127.0.0.1:9999/root.xml"
	for _, mode := range []string{"", "auto", "192.168.1.15"} {
		config.ClientIP = mode
		want := "127.0.0.1"
		if mode == "192.168.1.15" {
			want = mode
		}
		if address, err := config.clientAddress(); err != nil || address != want {
			test.Fatalf("mode %q: address=%s err=%v", mode, address, err)
		}
	}
	addresses := []net.Addr{
		&net.IPNet{IP: net.ParseIP("172.17.0.10"), Mask: net.CIDRMask(16, 32)},
		&net.IPNet{IP: net.ParseIP("192.168.1.15"), Mask: net.CIDRMask(24, 32)},
	}
	if !onGatewayNetwork("192.168.1.15", "192.168.1.1", addresses) || onGatewayNetwork("172.17.0.10", "192.168.1.1", addresses) {
		test.Fatal("failed to distinguish LAN source from bridge source")
	}
}

type gatewayTransport func(*http.Request) (*http.Response, error)

func (transport gatewayTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestClientReconnect(test *testing.T) {
	config := configured()
	config.ClientIP = "auto"
	config.Gateway = "http://192.168.1.1/root"
	config.DryRun = false
	provider := setup(test, config)
	if err := provider.Init(); err != nil {
		test.Fatal(err)
	}
	var writes []string
	var mapping string
	offline := false
	provider.client.Transport = gatewayTransport(func(request *http.Request) (*http.Response, error) {
		status := 200
		var body string
		switch request.URL.Path {
		case "/api/rawdata":
			body = `{"routers":{"site@file":{"status":"enabled","entryPoints":["web"]}}}`
		case "/root":
			body = `<root><service><serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType><controlURL>/wan</controlURL></service></root>`
		case "/wan":
			if offline {
				return nil, fmt.Errorf("gateway offline")
			}
			action := strings.Split(strings.Trim(request.Header.Get("SOAPAction"), `"`), "#")[1]
			body = "<" + action + "Response/>"
			switch action {
			case "GetSpecificPortMappingEntry":
				if mapping == "" {
					status = 500
					body = `<Fault><detail><UPnPError><errorCode>714</errorCode></UPnPError></detail></Fault>`
				} else {
					body = `<GetSpecificPortMappingEntryResponse><NewInternalClient>` + mapping + `</NewInternalClient><NewInternalPort>443</NewInternalPort><NewPortMappingDescription>traefik-upnp-default</NewPortMappingDescription></GetSpecificPortMappingEntryResponse>`
				}
			case "AddPortMapping":
				payload, err := io.ReadAll(request.Body)
				if err != nil || mapping != "" || !strings.Contains(string(payload), "<NewInternalClient>"+provider.clientIP+"</NewInternalClient>") {
					test.Fatalf("invalid add request %s", payload)
				}
				mapping = provider.clientIP
				writes = append(writes, "add "+mapping)
			case "DeletePortMapping":
				writes = append(writes, "delete "+mapping)
				mapping = ""
			}
			body = "<Envelope><Body>" + body + "</Body></Envelope>"
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	provider.syncAddress("192.168.1.8")
	offline = true
	provider.syncAddress("192.168.1.8")
	if len(writes) != 1 || provider.control != "" {
		test.Fatalf("disconnect: %v", writes)
	}
	offline = false
	provider.syncAddress("192.168.1.9")
	provider.syncAddress("192.168.1.9")
	if strings.Join(writes, ",") != "add 192.168.1.8,delete 192.168.1.8,add 192.168.1.9" {
		test.Fatalf("migration: %v", writes)
	}
	mapping = "192.168.1.20"
	provider.syncAddress("192.168.1.10")
	if len(writes) != 3 || mapping != "192.168.1.20" {
		test.Fatalf("foreign mapping altered: %v", writes)
	}
}

func TestGatewayReadOnly(test *testing.T) {
	address := os.Getenv("UPNP_TEST_GATEWAY")
	if address == "" {
		test.Skip("set UPNP_TEST_GATEWAY for an opt-in read-only gateway check")
	}
	config := configured()
	config.Gateway = address
	provider := setup(test, config)
	if err := provider.Init(); err != nil {
		test.Fatal(err)
	}
	if err := provider.connect(); err != nil {
		test.Fatal(err)
	}
	reply, err := provider.soap("GetSpecificPortMappingEntry", `<NewRemoteHost></NewRemoteHost><NewExternalPort>8443</NewExternalPort><NewProtocol>TCP</NewProtocol>`)
	if err != nil {
		test.Fatal(err)
	}
	test.Logf("service=%s TCP/8443 occupied=%t", provider.service, reply != nil)
}

func TestRouteSelection(test *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		fmt.Fprint(writer, `{"routers":{"api@internal":{"status":"enabled","entryPoints":["admin"]},"old@file":{"status":"disabled","entryPoints":["old"]},"app@docker":{"status":"enabled","using":["web"]}},"tcpRouters":{"game@file":{"status":"enabled","entryPoints":["game"]}},"udpRouters":{"dns@file":{"status":"enabled","entryPoints":["dns"]}}}`)
	}))
	defer server.Close()
	config := configured()
	config.APIURL = server.URL
	active, err := setup(test, config).active()
	if err != nil || len(active) != 3 || !active["TCP:web"] || !active["TCP:game"] || !active["UDP:dns"] {
		test.Fatalf("active=%v error=%v", active, err)
	}
}

func TestNoUnsafeWrites(test *testing.T) {
	for _, scenario := range []string{"preview", "conflict", "api-down", "malformed", "fault", "wrong-client", "wrong-port"} {
		test.Run(scenario, func(test *testing.T) {
			var writes, reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/api/rawdata":
					switch scenario {
					case "api-down":
						writer.WriteHeader(503)
					case "malformed":
						fmt.Fprint(writer, `{"routers":null}`)
					case "wrong-port", "wrong-client":
						fmt.Fprint(writer, `{"routers":{}}`)
					default:
						fmt.Fprint(writer, `{"routers":{"site@file":{"status":"enabled","entryPoints":["web"]}}}`)
					}
				case "/root":
					fmt.Fprint(writer, `<root><service><serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType><controlURL>/wan</controlURL></service></root>`)
				case "/wan":
					if !strings.Contains(request.Header.Get("SOAPAction"), "#GetSpecificPortMappingEntry") {
						writes.Add(1)
						return
					}
					reads.Add(1)
					if scenario == "preview" || scenario == "fault" {
						code := 714
						if scenario == "fault" {
							code = 501
						}
						writer.WriteHeader(500)
						fmt.Fprintf(writer, `<Envelope><Body><Fault><detail><UPnPError><errorCode>%d</errorCode></UPnPError></detail></Fault></Body></Envelope>`, code)
						return
					}
					owner, host, port := "traefik-upnp-default", "192.168.1.8", 443
					switch scenario {
					case "conflict":
						owner = "other"
					case "wrong-client":
						host = "192.168.1.9"
					case "wrong-port":
						port = 444
					}
					fmt.Fprintf(writer, `<Envelope><Body><GetSpecificPortMappingEntryResponse><NewInternalClient>%s</NewInternalClient><NewInternalPort>%d</NewInternalPort><NewPortMappingDescription>%s</NewPortMappingDescription></GetSpecificPortMappingEntryResponse></Body></Envelope>`, host, port, owner)
				}
			}))
			defer server.Close()
			config := configured()
			config.APIURL = server.URL
			config.Gateway = server.URL + "/root"
			if scenario != "preview" {
				config.DryRun = false
			}
			provider := setup(test, config)
			if err := provider.Init(); err != nil {
				test.Fatal(err)
			}
			provider.syncOnce()
			provider.syncOnce()
			apiFailed := scenario == "api-down" || scenario == "malformed"
			if writes.Load() != 0 || apiFailed != (reads.Load() == 0) {
				test.Fatalf("unexpected gateway activity: writes=%d reads=%d", writes.Load(), reads.Load())
			}
			if scenario == "preview" && provider.rules[0].last != "would create" {
				test.Fatalf("missing dry-run preview: %s", provider.rules[0].last)
			}
		})
	}
}
