package traefik_upnp

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	APIURL          string   `json:"apiURL,omitempty"`
	Gateway         string   `json:"gateway,omitempty"`
	ClientIP        string   `json:"clientIP,omitempty"`
	Rules           []string `json:"rules,omitempty"`
	IntervalSeconds int      `json:"intervalSeconds,omitempty"`
	LeaseSeconds    int      `json:"leaseSeconds,omitempty"`
	Instance        string   `json:"instance,omitempty"`
	DryRun          bool     `json:"dryRun"`
}

func CreateConfig() *Config {
	return &Config{
		ClientIP:        "auto",
		APIURL:          "http://127.0.0.1:8080",
		IntervalSeconds: 30,
		LeaseSeconds:    3600,
		Instance:        "default",
		DryRun:          true,
	}
}

type rule struct {
	entry    string
	protocol string
	external int
	internal int
	missing  int
	renewAt  time.Time
	managed  string
	last     string
}

type Provider struct {
	ctx      context.Context
	cancel   context.CancelFunc
	config   *Config
	client   *http.Client
	rules    []*rule
	service  string
	control  string
	clientIP string
}

func New(ctx context.Context, config *Config, name string) (*Provider, error) {
	client := &http.Client{
		Timeout:   4 * time.Second,
		Transport: &http.Transport{IdleConnTimeout: time.Minute},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	worker, cancel := context.WithCancel(ctx)
	return &Provider{ctx: worker, cancel: cancel, config: config, client: client}, nil
}

func localIPv4(address string) bool {
	ip := net.ParseIP(address)
	return ip.To4() != nil && (ip.IsPrivate() || ip.IsLoopback())
}

func (config *Config) automatic() bool {
	return config.ClientIP == "" || config.ClientIP == "auto"
}

func (config *Config) clientAddress() (string, error) {
	if !config.automatic() {
		return config.ClientIP, nil
	}
	host := config.Gateway
	if !localIPv4(host) {
		root, err := url.Parse(host)
		if err != nil {
			return "", err
		}
		host = root.Hostname()
	}
	conn, err := net.DialTimeout("udp4", net.JoinHostPort(host, "1900"), time.Second)
	if err != nil {
		return "", err
	}
	address, _, err := net.SplitHostPort(conn.LocalAddr().String())
	conn.Close()
	if err != nil {
		return "", err
	}
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return "", err
	}
	if !onGatewayNetwork(address, host, addresses) {
		return "", fmt.Errorf("source %s is not on the gateway subnet, check host networking or set clientIP explicitly", address)
	}
	return address, nil
}

func onGatewayNetwork(address, gateway string, addresses []net.Addr) bool {
	if !localIPv4(address) {
		return false
	}
	for _, network := range addresses {
		ip, subnet, err := net.ParseCIDR(network.String())
		if err == nil && ip.String() == address && subnet.Contains(net.ParseIP(gateway)) {
			return true
		}
	}
	return false
}

func (provider *Provider) Init() error {
	config := provider.config
	endpoint, err := url.Parse(config.APIURL)
	if err != nil || endpoint.Scheme != "http" || endpoint.Hostname() != "127.0.0.1" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return fmt.Errorf("apiURL must use http://127.0.0.1 with a local Traefik API")
	}
	if (!config.automatic() && !localIPv4(config.ClientIP)) || !regexp.MustCompile(`^[A-Za-z0-9_-]{1,20}$`).MatchString(config.Instance) {
		return fmt.Errorf("expected auto or a private clientIP and a short alphanumeric instance ID")
	}
	if !localIPv4(config.Gateway) && !validRoot(config.Gateway) {
		return fmt.Errorf("gateway must be a private IPv4 address or HTTP device description URL")
	}
	if config.IntervalSeconds < 1 || config.IntervalSeconds > 3600 || config.LeaseSeconds < 60 || config.LeaseSeconds > 86400 || config.LeaseSeconds < 4*config.IntervalSeconds {
		return fmt.Errorf("interval must be 1..3600 seconds and lease 60..86400 seconds, at least four intervals")
	}
	if len(config.Rules) == 0 {
		return fmt.Errorf("at least one explicit entryPoint:protocol:externalPort:hostPort rule is required")
	}
	seen := make(map[string]bool)
	provider.rules = nil
	for _, spec := range config.Rules {
		parts := strings.Split(spec, ":")
		if len(parts) != 4 || parts[0] == "" {
			return fmt.Errorf("invalid rule %q", spec)
		}
		protocol := strings.ToUpper(parts[1])
		external, errExt := strconv.Atoi(parts[2])
		internal, errInt := strconv.Atoi(parts[3])
		key := protocol + strconv.Itoa(external)
		if (protocol != "TCP" && protocol != "UDP") || errExt != nil || errInt != nil || external < 1 || external > 65535 || internal < 1 || internal > 65535 || seen[key] {
			return fmt.Errorf("invalid or duplicate mapping %q", spec)
		}
		seen[key] = true
		provider.rules = append(provider.rules, &rule{entry: parts[0], protocol: protocol, external: external, internal: internal})
	}
	return nil
}

func (provider *Provider) Provide(output chan<- json.Marshaler) error {
	fmt.Printf("traefik-upnp: started dryRun=%t rules=%d\n", provider.config.DryRun, len(provider.rules))
	go provider.run()
	return nil
}

func (provider *Provider) Stop() error {
	provider.cancel()
	provider.client.CloseIdleConnections()
	return nil
}

func (provider *Provider) run() {
	for {
		provider.syncOnce()
		select {
		case <-provider.ctx.Done():
			return
		case <-time.After(time.Duration(provider.config.IntervalSeconds) * time.Second):
		}
	}
}

type router struct {
	Status      string   `json:"status"`
	EntryPoints []string `json:"entryPoints"`
	Using       []string `json:"using"`
}

func (provider *Provider) active() (map[string]bool, error) {
	endpoint := strings.TrimRight(provider.config.APIURL, "/") + "/api/rawdata"
	body, err := provider.get(endpoint)
	if err != nil {
		return nil, err
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(body, &data); err != nil || len(data) == 0 {
		return nil, fmt.Errorf("invalid or empty Traefik snapshot")
	}
	active := make(map[string]bool)
	recognized := false
	for _, group := range []string{"routers", "tcpRouters", "udpRouters"} {
		raw, present := data[group]
		if !present {
			continue
		}
		recognized = true
		var routers map[string]router
		if err := json.Unmarshal(raw, &routers); err != nil || routers == nil {
			return nil, fmt.Errorf("invalid %s snapshot", group)
		}
		protocol := "TCP"
		if group == "udpRouters" {
			protocol = "UDP"
		}
		for name, route := range routers {
			if route.Status == "" {
				return nil, fmt.Errorf("missing %s router status", group)
			}
			if strings.HasSuffix(name, "@internal") || route.Status != "enabled" {
				continue
			}
			entries := route.Using
			if len(entries) == 0 {
				entries = route.EntryPoints
			}
			for _, entry := range entries {
				active[protocol+":"+entry] = true
			}
		}
	}
	if !recognized {
		return nil, fmt.Errorf("no router groups in snapshot")
	}
	return active, nil
}

func (provider *Provider) syncOnce() {
	defer func() {
		if failure := recover(); failure != nil {
			log.Printf("traefik-upnp: recovered: %v", failure)
		}
	}()
	address, err := provider.config.clientAddress()
	if err != nil {
		provider.control = ""
		provider.client.CloseIdleConnections()
		log.Printf("traefik-upnp: clientIP unavailable, skipping: %v", err)
		return
	}
	provider.syncAddress(address)
}

func (provider *Provider) syncAddress(address string) {
	if address != provider.clientIP {
		provider.control = ""
		provider.client.CloseIdleConnections()
		provider.clientIP = address
		fmt.Printf("traefik-upnp: clientIP=%s\n", address)
		for _, item := range provider.rules {
			item.last = ""
			item.renewAt = time.Time{}
		}
	}
	active, err := provider.active()
	if err != nil {
		log.Printf("traefik-upnp: API unavailable, skipping: %v", err)
		return
	}
	if provider.control == "" {
		if err := provider.connect(); err != nil {
			log.Printf("traefik-upnp: gateway unavailable: %v", err)
			return
		}
	}
	for _, item := range provider.rules {
		wanted := active[item.protocol+":"+item.entry]
		if wanted {
			item.missing = 0
		} else if item.missing == 0 {
			item.missing++
			continue
		}
		result, err := provider.reconcile(item, wanted)
		if err != nil {
			result = err.Error()
		}
		if item.last != result {
			fmt.Printf("traefik-upnp: %s %s/%d %s\n", item.entry, item.protocol, item.external, result)
			item.last = result
		}
		if provider.control == "" {
			return
		}
	}
}
