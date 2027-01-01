// tdoad is the TDOA collector and console: it subscribes to receiver
// traffic, keeps it in its own private database, locates transmitters, and
// serves the public project page plus the signed-in console.
//
//	tdoad serve  [-config FILE]
//	tdoad user add NAME [admin|viewer]   one-time password written to a 0600 file
//	tdoad user reset NAME                new one-time password + clears TOTP
//	tdoad user list
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"tdoaweb/internal/auth"
	"tdoaweb/internal/broker"
	"tdoaweb/internal/engine"
	"tdoaweb/internal/ingest"
	"tdoaweb/internal/metrics"
	"tdoaweb/internal/sim"
	"tdoaweb/internal/store"
	"tdoaweb/internal/web"
)

const version = "1.0.0"

type config struct {
	Listen        []string          `json:"listen"`
	DB            string            `json:"db"`
	KeyFile       string            `json:"keyFile"`
	SiteDir       string            `json:"siteDir"`
	TileCache     string            `json:"tileCache"`
	TrustProxy    bool              `json:"trustProxy"`
	AllowOrigins  []string          `json:"allowOrigins"`
	InsecureLocal bool              `json:"insecureLocal"`
	MQTT          ingest.MQTTConfig `json:"mqtt"`
	Broker        brokerConfig      `json:"broker"`
	// Metrics is a loopback-only address for the Prometheus /metrics page
	// (receiver and collector health, never positions); "" = off.
	Metrics struct {
		Listen string `json:"listen"`
	} `json:"metrics"`
}

// brokerConfig turns on the login check for the console's own broker.
type brokerConfig struct {
	// AuthListen is where the broker plugin asks (loopback only); "" = off.
	AuthListen string `json:"authListen"`
	// PublicURL is what receivers connect to, shown to admins with each login.
	PublicURL string `json:"publicUrl"`
}

func home(p string) string {
	if strings.HasPrefix(p, "~/") {
		h, _ := os.UserHomeDir()
		return filepath.Join(h, p[2:])
	}
	return p
}

func defaultConfigPath() string {
	if p := os.Getenv("TDOA_CONFIG"); p != "" {
		return p
	}
	return home("~/.config/tdoa/tdoad.json")
}

func loadConfig(path string) (*config, error) {
	c := &config{
		Listen:     []string{"127.0.0.1:8150", "[::1]:8150"},
		DB:         "~/.local/share/tdoa/tdoa.db",
		KeyFile:    "~/.config/tdoa/secret.key",
		TileCache:  "~/.cache/tdoa/tiles",
		TrustProxy: true,
	}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if st, _ := os.Stat(path); st != nil && st.Mode().Perm()&0o022 != 0 {
			return nil, fmt.Errorf("%s is writable by others; chmod 600 it", path)
		}
		d := json.NewDecoder(strings.NewReader(string(b)))
		d.DisallowUnknownFields()
		if err := d.Decode(c); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	c.DB, c.KeyFile, c.TileCache, c.SiteDir = home(c.DB), home(c.KeyFile), home(c.TileCache), home(c.SiteDir)
	c.MQTT.PassFile = home(c.MQTT.PassFile)
	for _, l := range c.Listen {
		host, _, err := net.SplitHostPort(l)
		if err != nil {
			return nil, fmt.Errorf("listen %q: %w", l, err)
		}
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			log.Printf("WARNING: listening on %s, not loopback only. The console expects to sit behind the tunnel.", l)
		}
	}
	return c, nil
}

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ExitOnError)
		cfgPath := fs.String("config", defaultConfigPath(), "config file")
		fs.Parse(os.Args[2:])
		serve(*cfgPath)
	case "user":
		userCmd(os.Args[2:])
	case "sim":
		// tdoad sim on|off: start or stop the simulator at the next service start.
		if len(os.Args) < 3 || (os.Args[2] != "on" && os.Args[2] != "off") {
			usage()
		}
		cfg, err := loadConfig(defaultConfigPath())
		if err != nil {
			log.Fatal(err)
		}
		st, _ := openAll(cfg)
		v := map[string]string{"on": "1", "off": "0"}[os.Args[2]]
		st.SetSetting("sim.running", v)
		st.Close()
		fmt.Println("simulator", os.Args[2], "from the next restart")
	case "reference":
		referenceCmd(os.Args[2:])
	case "receiver":
		receiverCmd(os.Args[2:])
	case "version":
		fmt.Println(version)
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: tdoad serve [-config FILE] | tdoad user add NAME [admin|viewer] | tdoad user reset NAME | tdoad user list | tdoad reference list | tdoad reference add PUBKEY LAT LON [NAME] [NOTE] | tdoad reference remove PUBKEY | tdoad receiver list | tdoad receiver add ID [NAME] | tdoad receiver login ID | tdoad receiver revoke ID | tdoad receiver remove ID [--delete-data] | tdoad receiver places ID | tdoad receiver place ID WHEN LAT LON [ALT] | tdoad receiver place ID WHEN remove")
	os.Exit(2)
}

func openAll(cfg *config) (*store.Store, *auth.Sealer) {
	os.MkdirAll(filepath.Dir(cfg.KeyFile), 0o700)
	seal, err := auth.LoadOrCreateKey(cfg.KeyFile)
	if err != nil {
		log.Fatalf("key: %v", err)
	}
	st, err := store.Open(cfg.DB)
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	return st, seal
}

func serve(cfgPath string) {
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	st, seal := openAll(cfg)
	defer st.Close()

	hub := web.NewHub()
	in := ingest.New(st)
	in.OnLive = hub.Publish
	in.UseHeader = func() bool { return st.Setting("stamp", "end") == "header" }
	eng := engine.New(st)
	sm := sim.New(in, st)
	ms := &ingest.MQTTState{}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				in.Flush(true)
				return
			case <-t.C:
				in.Flush(false)
			}
		}
	}()
	go eng.Run(ctx)

	closeMQTT, err := ingest.RunMQTT(cfg.MQTT, in, ms)
	if err != nil {
		log.Fatalf("mqtt: %v", err)
	}
	defer closeMQTT()

	brokerURL := ""
	var ba *broker.Auth
	if cfg.Broker.AuthListen != "" {
		host, _, err := net.SplitHostPort(cfg.Broker.AuthListen)
		if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
			log.Fatalf("broker.authListen must be a loopback address and port, not %q", cfg.Broker.AuthListen)
		}
		if cfg.MQTT.Username == "" || cfg.MQTT.PassFile == "" {
			log.Fatal("broker.authListen needs mqtt.username and mqtt.passFile: they are the collector's login")
		}
		ba = &broker.Auth{St: st, Prefix: cmpOr(cfg.MQTT.Prefix, "tdoa"), CollectorUser: cfg.MQTT.Username,
			CollectorPass: func() string { b, _ := os.ReadFile(cfg.MQTT.PassFile); return strings.TrimSpace(string(b)) }}
		ln, err := net.Listen("tcp", cfg.Broker.AuthListen)
		if err != nil {
			log.Fatalf("listen %s: %v", cfg.Broker.AuthListen, err)
		}
		bs := &http.Server{Handler: ba.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, MaxHeaderBytes: 8 << 10}
		go bs.Serve(ln)
		defer bs.Close()
		brokerURL = cfg.Broker.PublicURL
		log.Printf("broker login checks on %s (receivers connect to %s)", cfg.Broker.AuthListen, brokerURL)
	}

	srv := web.New(web.Config{SiteDir: cfg.SiteDir, TileCache: cfg.TileCache, TrustProxy: cfg.TrustProxy,
		AllowOrigins: cfg.AllowOrigins, Version: version, InsecureLocal: cfg.InsecureLocal, BrokerURL: brokerURL}, st, seal, eng, in, sm, ms, hub)
	go srv.Housekeep(ctx)
	sm.Resume()

	if cfg.Metrics.Listen != "" {
		host, _, err := net.SplitHostPort(cfg.Metrics.Listen)
		if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
			log.Fatalf("metrics.listen must be a loopback address and port, not %q", cfg.Metrics.Listen)
		}
		ln, err := net.Listen("tcp", cfg.Metrics.Listen)
		if err != nil {
			log.Fatalf("listen %s: %v", cfg.Metrics.Listen, err)
		}
		mh := &metrics.Source{St: st, In: in, Eng: eng, Sim: sm, MQTT: ms, Broker: ba, Version: version, Started: time.Now()}
		msrv := &http.Server{Handler: mh, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
			WriteTimeout: 30 * time.Second, MaxHeaderBytes: 8 << 10}
		go msrv.Serve(ln)
		defer msrv.Close()
		log.Printf("metrics on http://%s/metrics (health only, no positions)", cfg.Metrics.Listen)
	}

	if n := st.CountAdmins(); n == 0 {
		log.Printf("no admin account yet: run  tdoad user add <name> admin")
	}
	hs := &http.Server{Handler: srv, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 120 * time.Second,
		MaxHeaderBytes: 32 << 10}
	for _, l := range cfg.Listen {
		ln, err := net.Listen("tcp", l)
		if err != nil {
			log.Fatalf("listen %s: %v", l, err)
		}
		log.Printf("tdoad %s listening on %s", version, l)
		go hs.Serve(ln)
	}
	<-ctx.Done()
	log.Printf("shutting down")
	sm.Halt()
	sh, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hs.Shutdown(sh)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ---------- user management (local shell only) ----------

func userCmd(args []string) {
	if len(args) < 1 {
		usage()
	}
	cfg, err := loadConfig(defaultConfigPath())
	if err != nil {
		log.Fatal(err)
	}
	st, _ := openAll(cfg)
	defer st.Close()
	switch args[0] {
	case "list":
		us, _ := st.Users()
		for _, u := range us {
			fmt.Printf("%-20s %-7s totp=%v disabled=%v\n", u.Username, u.Role, u.TOTPOn, u.Disabled)
		}
	case "add":
		if len(args) < 2 {
			usage()
		}
		role := "admin"
		if len(args) > 2 {
			role = args[2]
		}
		if role != "admin" && role != "viewer" {
			log.Fatal("role must be admin or viewer")
		}
		pw := auth.RandomPassword()
		h, _ := auth.HashPassword(pw)
		if _, err := st.CreateUser(args[1], h, role, true); err != nil {
			log.Fatalf("create: %v", err)
		}
		st.Audit("(shell)", "", "user.create", args[1]+" "+role)
		writeOneTime(cfg, args[1], pw)
	case "reset":
		if len(args) < 2 {
			usage()
		}
		u, err := st.UserByName(args[1])
		if err != nil {
			log.Fatal("no such user")
		}
		pw := auth.RandomPassword()
		h, _ := auth.HashPassword(pw)
		st.SetPassword(u.ID, h, true)
		st.ResetTOTP(u.ID)
		st.DeleteSessions(u.ID)
		st.Audit("(shell)", "", "user.reset", args[1])
		writeOneTime(cfg, args[1], pw)
	default:
		usage()
	}
}

// ---------- reference nodes (local shell only) ----------

var pubkeyRe = regexp.MustCompile(`^[0-9A-F]{64}$`)

func referenceCmd(args []string) {
	if len(args) < 1 {
		usage()
	}
	cfg, err := loadConfig(defaultConfigPath())
	if err != nil {
		log.Fatal(err)
	}
	st, _ := openAll(cfg)
	defer st.Close()
	key := func(a string) string {
		k := strings.ToUpper(strings.TrimPrefix(a, "pk:"))
		if !pubkeyRe.MatchString(k) {
			log.Fatal("PUBKEY must be the full 64-hex public key")
		}
		return k
	}
	switch args[0] {
	case "list":
		ns, err := st.References(context.Background(), false)
		if err != nil {
			log.Fatal(err)
		}
		for _, n := range ns {
			fmt.Printf("%-24s %s  %.6f %.6f  events=%d multi=%d  %s\n", n.Name, n.Key[3:11], *n.RefLat, *n.RefLon, n.Events, n.Multi, n.Note)
		}
	case "add":
		if len(args) < 4 {
			usage()
		}
		k := key(args[1])
		var lat, lon float64
		if _, err := fmt.Sscan(args[2], &lat); err != nil || lat < -90 || lat > 90 {
			log.Fatal("bad LAT")
		}
		if _, err := fmt.Sscan(args[3], &lon); err != nil || lon < -180 || lon > 180 {
			log.Fatal("bad LON")
		}
		name, note := "", ""
		if len(args) > 4 {
			name = args[4]
		}
		if len(args) > 5 {
			note = args[5]
		}
		if len(note) > 200 {
			note = note[:200]
		}
		created, err := st.PreReference(k, name, lat, lon, note)
		if err != nil {
			log.Fatal(err)
		}
		// Packets already timed under a 2-3 byte prefix of this key join it now.
		if m := st.MergePrefixNodes(k, false); m > 0 {
			fmt.Printf("merged %d prefix-only node(s) into it\n", m)
			created = false
		}
		st.InvalidateSim(false)
		st.Audit("(shell)", "", "node.reference", fmt.Sprintf("pk:%s on=true %.6f,%.6f", k, lat, lon))
		if created {
			fmt.Println("marked (not heard by a receiver yet)")
		} else {
			fmt.Println("marked")
		}
	case "remove":
		if len(args) < 2 {
			usage()
		}
		k := key(args[1])
		if err := st.SetReference("pk:"+k, false, nil, nil, ""); err != nil {
			log.Fatal(err)
		}
		st.InvalidateSim(false)
		st.Audit("(shell)", "", "node.reference", "pk:"+k+" on=false")
		fmt.Println("unmarked")
	default:
		usage()
	}
}

// ---------- receiver broker logins (local shell only) ----------

func receiverCmd(args []string) {
	if len(args) < 1 {
		usage()
	}
	cfg, err := loadConfig(defaultConfigPath())
	if err != nil {
		log.Fatal(err)
	}
	st, _ := openAll(cfg)
	defer st.Close()
	id := ""
	if len(args) > 1 {
		id = args[1]
		if !broker.IDRe.MatchString(id) || strings.HasPrefix(id, "sim-") {
			log.Fatal("ID: 1-32 letters, digits, . _ -; not sim-")
		}
	}
	issue := func() {
		pw := auth.RandomPassword() + auth.RandomPassword()
		if ok, err := st.SetReceiverLogin(id, broker.Hash(pw)); err != nil || !ok {
			log.Fatalf("no such live receiver %s (%v)", id, err)
		}
		p := filepath.Join(filepath.Dir(cfg.KeyFile), "receiver-login-"+id+".pass")
		os.Remove(p)
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Fprintln(f, pw)
		f.Close()
		st.Audit("(shell)", "", "receiver.login", id+" new password")
		fmt.Printf("Broker password for %s written to %s (mode 600). Copy it to the receiver, then delete the file.\n", id, p)
	}
	switch args[0] {
	case "list":
		rxs, _ := st.Receivers()
		for _, r := range rxs {
			if r.Sim {
				continue
			}
			gone := ""
			if r.Removed {
				gone = "  (removed, data kept)"
			}
			fmt.Printf("%-16s login=%-5v issued=%s lastAuth=%s%s\n", r.ID, r.Login, ts(r.LoginAt), ts(r.AuthAt), gone)
		}
	case "add":
		if id == "" {
			usage()
		}
		name := ""
		if len(args) > 2 {
			name = args[2]
		}
		if err := st.CreateReceiver(id, name); err != nil {
			log.Fatalf("add: %v", err)
		}
		st.Audit("(shell)", "", "receiver.create", id)
		issue()
	case "login":
		if id == "" {
			usage()
		}
		issue()
	case "revoke":
		if id == "" {
			usage()
		}
		if ok, err := st.SetReceiverLogin(id, nil); err != nil || !ok {
			log.Fatalf("no such live receiver %s (%v)", id, err)
		}
		st.Audit("(shell)", "", "receiver.login", id+" revoked")
		fmt.Println("revoked")
	case "remove":
		if id == "" {
			usage()
		}
		purge := len(args) > 2 && args[2] == "--delete-data"
		if len(args) > 2 && !purge {
			usage()
		}
		res, err := st.RemoveReceiver(id, purge)
		if err != nil {
			log.Fatalf("no such live receiver %s (%v)", id, err)
		}
		if purge {
			st.Audit("(shell)", "", "receiver.remove", fmt.Sprintf("%s with its data (%d arrivals, %d transmissions deleted)", id, res.Arrivals, res.Events))
			fmt.Printf("removed %s and its data: %d arrivals and %d transmissions deleted, %d transmissions updated\n", id, res.Arrivals, res.Events, res.Updated)
		} else {
			st.Audit("(shell)", "", "receiver.remove", id+" (data kept)")
			fmt.Printf("removed %s; its data is kept and still counts\n", id)
		}
		fmt.Println("restart tdoad (or edit any receiver in the console) so estimates are recomputed")
	case "places":
		if id == "" {
			usage()
		}
		ps, err := st.Places(context.Background(), id)
		if err != nil {
			log.Fatal(err)
		}
		for _, p := range ps {
			from, to := "start", "now"
			if p.Since > 0 {
				from = time.Unix(p.Since, 0).Format("2006-01-02 15:04:05")
			}
			if p.Until > 0 {
				to = time.Unix(p.Until, 0).Format("2006-01-02 15:04:05")
			}
			fmt.Printf("%-19s to %-19s  %.6f, %.6f  %.0f m\n", from, to, p.Lat, p.Lon, p.Alt)
		}
	case "place": // where it was from a time until its next place, for moves made before the console kept them
		if len(args) != 4 && len(args) != 5 && len(args) != 6 {
			usage()
		}
		when, err := store.ParseWhen(args[2])
		if err != nil {
			log.Fatal(err)
		}
		if len(args) == 4 {
			if args[3] != "remove" {
				usage()
			}
			err = st.RemovePlace(id, when)
		} else {
			var v [3]float64
			for i, a := range args[3:] {
				if v[i], err = strconv.ParseFloat(a, 64); err != nil {
					log.Fatalf("bad number %q", a)
				}
			}
			if !(math.Abs(v[0]) <= 90 && math.Abs(v[1]) <= 180 && math.Abs(v[2]) < 9000) {
				log.Fatal("bad position")
			}
			err = st.SetPlace(id, when, v[0], v[1], v[2])
		}
		if err != nil {
			log.Fatalf("%s: %v", id, err)
		}
		st.Audit("(shell)", "", "receiver.place", strings.Join(args[1:], " "))
		fmt.Println("saved; automatic offsets start over and estimates are recomputed (up to about 10 minutes)")
	default:
		usage()
	}
}

func ts(t int64) string {
	if t == 0 {
		return "never"
	}
	return time.Unix(t, 0).Format("2006-01-02 15:04")
}

// writeOneTime puts a one-time password in a private file rather than on
// the terminal (where it would land in scrollback and logs).
func writeOneTime(cfg *config, name, pw string) {
	dir := filepath.Dir(cfg.KeyFile)
	p := filepath.Join(dir, "one-time-password-"+name+".txt")
	os.Remove(p)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Fprintf(f, "%s\n", pw)
	f.Close()
	fmt.Printf("One-time password for %s written to %s (mode 600).\nSign in, set up the authenticator app, choose a new password, then delete the file.\n", name, p)
}
