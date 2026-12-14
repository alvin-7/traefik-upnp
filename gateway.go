package traefik_upnp

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (provider *Provider) request(method, endpoint, action, payload string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(provider.ctx, method, endpoint, strings.NewReader(payload))
	if err != nil {
		return nil, 0, err
	}
	if action != "" {
		req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
		req.Header.Set("SOAPAction", `"`+provider.service+"#"+action+`"`)
	}
	response, err := provider.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	const limit = 8 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if len(body) > limit {
		return nil, 0, fmt.Errorf("response exceeds 8 MiB")
	}
	return body, response.StatusCode, err
}

func (provider *Provider) get(endpoint string) ([]byte, error) {
	body, status, err := provider.request("GET", endpoint, "", "")
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, fmt.Errorf("GET %s: HTTP %d", endpoint, status)
	}
	return body, nil
}

func validRoot(address string) bool {
	root, err := url.Parse(address)
	return err == nil && root.Scheme == "http" && root.User == nil && localIPv4(root.Hostname())
}

func discover(address string) (string, error) {
	conn, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return "", err
	}
	query := "M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 2\r\nST: urn:schemas-upnp-org:device:InternetGatewayDevice:1\r\n\r\n"
	group := &net.UDPAddr{IP: net.ParseIP("239.255.255.250"), Port: 1900}
	if _, err := conn.WriteTo([]byte(query), group); err != nil {
		return "", err
	}
	buffer := make([]byte, 4096)
	for {
		size, sender, err := conn.ReadFrom(buffer)
		if err != nil {
			return "", fmt.Errorf("SSDP: %w (try a fixed device description URL)", err)
		}
		host, _, err := net.SplitHostPort(sender.String())
		if err != nil || host != address {
			continue
		}
		for _, line := range strings.Split(string(buffer[:size]), "\n") {
			key, value, ok := strings.Cut(line, ":")
			location := strings.TrimSpace(value)
			if ok && strings.EqualFold(key, "location") && validRoot(location) {
				root, _ := url.Parse(location)
				if root.Hostname() == address {
					return location, nil
				}
			}
		}
	}
}

type serviceInfo struct {
	Type    string `xml:"serviceType"`
	Control string `xml:"controlURL"`
}

func (provider *Provider) connect() error {
	address := provider.config.Gateway
	if localIPv4(address) {
		location, err := discover(address)
		if err != nil {
			return err
		}
		address = location
	}
	body, err := provider.get(address)
	if err != nil {
		return err
	}
	base, err := url.Parse(address)
	if err != nil {
		return err
	}
	decoder := xml.NewDecoder(bytes.NewReader(body))
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return fmt.Errorf("no compatible WAN connection service")
		}
		if err != nil {
			return err
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local != "service" {
			continue
		}
		var service serviceInfo
		if err := decoder.DecodeElement(&service, &start); err != nil {
			return err
		}
		switch service.Type {
		case "urn:schemas-upnp-org:service:WANIPConnection:1", "urn:schemas-upnp-org:service:WANIPConnection:2", "urn:schemas-upnp-org:service:WANPPPConnection:1":
			endpoint, err := base.Parse(service.Control)
			if err != nil || service.Control == "" || endpoint.Hostname() != base.Hostname() || !validRoot(endpoint.String()) {
				return fmt.Errorf("invalid UPnP control URL")
			}
			provider.service = service.Type
			provider.control = endpoint.String()
			return nil
		}
	}
}

type envelope struct {
	Code    int `xml:"Body>Fault>detail>UPnPError>errorCode"`
	Mapping struct {
		Client      string `xml:"NewInternalClient"`
		Port        int    `xml:"NewInternalPort"`
		Description string `xml:"NewPortMappingDescription"`
	} `xml:"Body>GetSpecificPortMappingEntryResponse"`
}

func (provider *Provider) soap(action, fields string) (*envelope, error) {
	payload := `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:` + action + ` xmlns:u="` + provider.service + `">` + fields + `</u:` + action + `></s:Body></s:Envelope>`
	body, status, err := provider.request("POST", provider.control, action, payload)
	if err != nil {
		provider.control = ""
		return nil, err
	}
	var reply envelope
	if err := xml.Unmarshal(body, &reply); err != nil || status == 404 {
		provider.control = ""
		return nil, fmt.Errorf("%s invalid response (HTTP %d)", action, status)
	}
	if reply.Code == 714 && action == "GetSpecificPortMappingEntry" {
		return nil, nil
	}
	if status != 200 || reply.Code != 0 || !bytes.Contains(body, []byte(action+"Response")) {
		return nil, fmt.Errorf("%s HTTP %d UPnP error %d", action, status, reply.Code)
	}
	return &reply, nil
}

func (provider *Provider) reconcile(item *rule, wanted bool) (string, error) {
	config := provider.config
	description := "traefik-upnp-" + config.Instance
	key := `<NewRemoteHost></NewRemoteHost><NewExternalPort>` + strconv.Itoa(item.external) + `</NewExternalPort><NewProtocol>` + item.protocol + `</NewProtocol>`
	current, err := provider.soap("GetSpecificPortMappingEntry", key)
	if err != nil {
		return "", err
	}
	if current != nil {
		mapping := current.Mapping
		moving := mapping.Client != provider.clientIP
		knownOld := config.automatic() && item.managed != "" && mapping.Client == item.managed
		if mapping.Description != description || mapping.Port != item.internal || (moving && !knownOld) {
			item.managed = ""
			return "conflict, left untouched", nil
		}
		if !wanted || moving {
			if config.DryRun {
				if wanted {
					return "would migrate", nil
				}
				return "would delete", nil
			}
			if _, err := provider.soap("DeletePortMapping", key); err != nil {
				return "", err
			}
			item.managed = ""
			if !wanted {
				return "deleted", nil
			}
			current, err = provider.soap("GetSpecificPortMappingEntry", key)
			if err != nil {
				return "", err
			}
			if current != nil {
				return "port still occupied after release, left untouched", nil
			}
		} else if time.Now().Before(item.renewAt) {
			return "active", nil
		}
	} else {
		item.managed = ""
		if !wanted {
			return "inactive", nil
		}
	}
	if config.DryRun {
		if current != nil {
			return "would renew", nil
		}
		return "would create", nil
	}
	fields := fmt.Sprintf("<NewInternalPort>%d</NewInternalPort><NewInternalClient>%s</NewInternalClient><NewEnabled>1</NewEnabled><NewPortMappingDescription>%s</NewPortMappingDescription><NewLeaseDuration>%d</NewLeaseDuration>", item.internal, provider.clientIP, description, config.LeaseSeconds)
	if _, err := provider.soap("AddPortMapping", key+fields); err != nil {
		return "", err
	}
	item.managed = provider.clientIP
	item.renewAt = time.Now().Add(time.Duration(config.LeaseSeconds) * time.Second / 2)
	if current == nil {
		return "created", nil
	}
	return "renewed", nil
}
