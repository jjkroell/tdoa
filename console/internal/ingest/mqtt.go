package ingest

import (
	"crypto/tls"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// MQTTConfig is how the collector reaches the broker.
type MQTTConfig struct {
	URL      string `json:"url"`      // mqtt://, mqtts://, ws://, wss://
	Username string `json:"username"` // a subscriber limited to tdoa/#
	PassFile string `json:"passFile"` // one line, chmod 600
	ClientID string `json:"clientId"`
	Prefix   string `json:"prefix"` // topic prefix, default "tdoa"
}

// MQTTState is shown on the admin page.
type MQTTState struct {
	Connected atomic.Bool
	Since     atomic.Int64
	LastMsg   atomic.Int64
	LastErr   atomic.Value
}

// RunMQTT subscribes to <prefix>/+/packets and <prefix>/+/status and feeds
// in. It returns at once; paho reconnects by itself.
func RunMQTT(cfg MQTTConfig, in *Ingest, state *MQTTState) (func(), error) {
	if cfg.URL == "" {
		return func() {}, nil
	}
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "mqtt", "tcp":
		u.Scheme = "tcp"
	case "mqtts", "ssl":
		u.Scheme = "ssl"
	case "ws", "wss":
	default:
		return nil, fmt.Errorf("mqtt url must start with mqtt://, mqtts://, ws:// or wss://")
	}
	if u.Scheme == "tcp" || u.Scheme == "ws" {
		if h := u.Hostname(); h != "127.0.0.1" && h != "localhost" && h != "::1" && !strings.HasSuffix(h, ".internal") {
			log.Printf("mqtt: WARNING %s is not encrypted; receiver positions would cross the network in the clear", u.Host)
		}
	}
	prefix := cfg.Prefix
	if prefix == "" {
		prefix = "tdoa"
	}
	pass := ""
	if cfg.PassFile != "" {
		st, err := os.Stat(cfg.PassFile)
		if err != nil {
			return nil, err
		}
		if st.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("%s is readable by others; chmod 600 it", cfg.PassFile)
		}
		b, err := os.ReadFile(cfg.PassFile)
		if err != nil {
			return nil, err
		}
		pass = strings.TrimSpace(string(b))
	}
	id := cfg.ClientID
	if id == "" {
		id = "tdoa-collector"
	}
	o := mqtt.NewClientOptions().AddBroker(u.String()).SetClientID(id).SetUsername(cfg.Username).SetPassword(pass).
		SetCleanSession(false). // the broker holds QoS 1 messages while we are down
		SetAutoReconnect(true).SetMaxReconnectInterval(60 * time.Second).SetConnectRetry(true).
		SetKeepAlive(45 * time.Second).SetOrderMatters(false).
		SetTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12})
	handler := func(_ mqtt.Client, m mqtt.Message) {
		state.LastMsg.Store(time.Now().Unix())
		parts := strings.Split(m.Topic(), "/")
		if len(parts) != 3 || parts[0] != prefix || (parts[2] != "packets" && parts[2] != "status") {
			return
		}
		if err := in.Handle("mqtt", parts[1], m.Payload(), false); err != nil {
			log.Printf("mqtt: %s: %v", parts[1], err)
		}
	}
	o.SetOnConnectHandler(func(c mqtt.Client) {
		state.Connected.Store(true)
		state.Since.Store(time.Now().Unix())
		log.Printf("mqtt: connected to %s as %s", u.Host, cfg.Username)
		t := c.SubscribeMultiple(map[string]byte{prefix + "/+/packets": 1, prefix + "/+/status": 1}, handler)
		go func() {
			if t.WaitTimeout(10*time.Second) && t.Error() != nil {
				state.LastErr.Store(t.Error().Error())
				log.Printf("mqtt: subscribe: %v", t.Error())
			}
		}()
	})
	o.SetConnectionLostHandler(func(_ mqtt.Client, err error) {
		state.Connected.Store(false)
		state.LastErr.Store(err.Error())
		log.Printf("mqtt: connection lost: %v", err)
	})
	c := mqtt.NewClient(o)
	c.Connect()
	return func() { c.Disconnect(500) }, nil
}
