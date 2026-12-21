// enzo-webui: small management web interface for a Debian network node (Raspberry Pi, AMX Enzo).
//
// One static binary (HTML/JS/CSS embedded), served over HTTPS on port 9090.
// Login uses the Linux accounts (/etc/shadow); only members of the "sudo"
// group may change anything. Runs as root because it edits the network
// configuration, manages users and installs packages.
package main

import (
	"context"
	"crypto/tls"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

//go:embed static
var staticFiles embed.FS

var version = "dev"

type server struct {
	stateDir string
	sessions *sessionStore
	limiter  *loginLimiter
	net      *netManager
	fw       *fwManager
	apps     *appManager
	updates  *updateManager
}

func main() {
	listen := flag.String("listen", ":9090", "address to listen on")
	stateDir := flag.String("state", "/var/lib/enzo-webui", "directory for the TLS certificate and settings")
	plain := flag.Bool("insecure-http", false, "serve plain HTTP (development only)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	installApp := flag.String("install-app", "", "install this app (as on the Apps page) in the foreground and exit")
	flag.StringVar(&dhcpClientID, "dhcp-client-id", "", "DHCPv4 client identifier for the ports: mac, or empty for networkd's default (duid)")
	flag.StringVar(&updateRepo, "update-repo", updateRepo, "GitHub repository (owner/name) whose releases update this WebUI")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if *installApp != "" {
		os.Exit(installAppCLI(*installApp))
	}
	if dhcpClientID != "" && dhcpClientID != "mac" && dhcpClientID != "duid" {
		log.Fatalf("-dhcp-client-id %q: use mac or duid", dhcpClientID)
	}
	if !repoRe.MatchString(updateRepo) {
		log.Fatalf("-update-repo %q is not owner/name", updateRepo)
	}

	if err := os.MkdirAll(*stateDir, 0o700); err != nil {
		log.Fatal(err)
	}
	s := &server{
		stateDir: *stateDir,
		sessions: newSessionStore(),
		limiter:  newLoginLimiter(),
		net:      newNetManager(filepath.Join(*stateDir, "network.json")),
		fw:       newFwManager(*stateDir),
		apps:     newAppManager(),
		updates:  newUpdateManager(),
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	s.net.recoverUnconfirmed()
	s.fw.recoverUnconfirmed()
	go s.net.fallbackLoop(ctx)

	srv := &http.Server{
		Addr:              *listen,
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()

	log.Printf("enzo-webui %s listening on %s", version, *listen)
	var err error
	if *plain {
		err = srv.ListenAndServe()
	} else {
		var cert tls.Certificate
		cert, err = loadOrCreateCert(*stateDir)
		if err != nil {
			log.Fatal(err)
		}
		cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}}
		var ln net.Listener
		ln, err = net.Listen("tcp", *listen)
		if err != nil {
			log.Fatal(err)
		}
		// TLS, plus a redirect to https:// for plain-HTTP requests on the same port
		err = srv.Serve(newHTTPSListener(ln, cfg))
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFiles, "static")
	mux.Handle("GET /", http.FileServerFS(static))

	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.auth(false, s.handleLogout))
	mux.HandleFunc("GET /api/me", s.auth(false, s.handleMe))
	mux.HandleFunc("GET /api/status", s.auth(false, s.handleStatus))

	mux.HandleFunc("GET /api/network", s.auth(false, s.handleNetworkGet))
	mux.HandleFunc("POST /api/network", s.auth(true, s.handleNetworkApply))
	mux.HandleFunc("GET /api/firewall", s.auth(false, s.handleFirewallGet))
	mux.HandleFunc("POST /api/firewall", s.auth(true, s.handleFirewallApply))
	mux.HandleFunc("GET /api/pending", s.auth(false, s.handlePendingGet))
	mux.HandleFunc("POST /api/confirm", s.auth(true, s.handleConfirm))

	mux.HandleFunc("GET /api/users", s.auth(false, s.handleUsersList))
	mux.HandleFunc("POST /api/users", s.auth(true, s.handleUserCreate))
	mux.HandleFunc("PUT /api/users/{name}", s.auth(true, s.handleUserUpdate))
	mux.HandleFunc("DELETE /api/users/{name}", s.auth(true, s.handleUserDelete))

	mux.HandleFunc("GET /api/apps", s.auth(false, s.handleAppsList))
	mux.HandleFunc("POST /api/apps/{id}/{action}", s.auth(true, s.handleAppAction))
	mux.HandleFunc("GET /api/jobs/{id}", s.auth(false, s.handleJob))
	// app interfaces behind this WebUI's login; the admin check is in the handler
	mux.HandleFunc("GET /apps/{id}/", s.handleAppProxy)
	mux.HandleFunc("POST /apps/{id}/", s.handleAppProxy)
	mux.HandleFunc("GET /apps/{id}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path+"/", http.StatusMovedPermanently)
	})

	mux.HandleFunc("POST /api/system/{action}", s.auth(true, s.handleSystem))
	mux.HandleFunc("GET /api/updates", s.auth(false, s.handleUpdatesGet))
	mux.HandleFunc("POST /api/updates/{what}", s.auth(true, s.handleUpdatesRun))
	return securityHeaders(mux)
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("Cache-Control", "no-store")
		h.ServeHTTP(w, r)
	})
}

// ---- small JSON helpers ----

type apiError struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, apiError{msg})
}

func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}
