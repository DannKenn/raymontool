// Command raymontool-agent sends one machine's metrics and SMART data to a
// raymontool server. It has no interface and listens on no port: it dials out,
// and the answer to each report carries the actions queued for its disks.
//
// With -healthcheck it instead exits 0 iff the running agent delivered a report
// (or started) within the last three minutes.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	certPath      = "/agent/ca.crt"
	serverName    = "raymontool"
	maxReportData = 6 << 20
)

// note: variables only so the pairing test can build an agent with
// -ldflags "-X main.agentPort=… -X main.reportEvery=…"; nothing writes them at
// run time.
// why: that test runs next to a server already using port 2224, and cannot
// wait 30 s per exchange.
var (
	agentPort                      = "2224"
	reportEvery                    = "30s"
	reportInterval, reportEveryErr = interval(reportEvery)
)

// interval parses a report period; anything unusable means the 30 s default and
// an error saying why.
func interval(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err == nil && d <= 0 {
		err = errors.New("not positive")
	}
	if err != nil {
		// note: %w keeps the parse error inspectable.
		return 30 * time.Second, fmt.Errorf("report interval: %w", err)
	}
	return d, nil
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{AddSource: true}))
	slog.SetDefault(log)
	// note: needs none of the agent's configuration, only its environment's
	// state and temporary directories.
	if len(os.Args) == 2 && os.Args[1] == "-healthcheck" {
		if err := healthy(time.Now()); err != nil {
			log.Error("unhealthy", "err", err)
			os.Exit(1)
		}
		return
	}
	// note: ctx is cancelled by SIGINT/SIGTERM; it stops both loops, kills a
	// running smartctl and aborts an in-flight request.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, log)
	stop()
	if err != nil {
		log.Error("agent stopped", "err", err)
		os.Exit(1)
	}
}

type config struct {
	server     *url.URL // raymontool's web address, e.g. http://nas:2222
	pin, token string
	root       string // the host's root filesystem
}

// loadConfig reads the environment. The token may come from a file, or from
// systemd's LoadCredential=, instead of a variable.
func loadConfig() (config, error) {
	c := config{pin: os.Getenv("RAYMON_PIN"), token: os.Getenv("RAYMON_TOKEN"), root: os.Getenv("RAYMON_ROOT")}
	if c.root == "" {
		c.root = "/"
	}
	var err error
	c.server, err = url.Parse(os.Getenv("RAYMON_SERVER"))
	if err != nil || (c.server.Scheme != "http" && c.server.Scheme != "https") || c.server.Hostname() == "" {
		return c, errors.New("RAYMON_SERVER must be raymontool's address, e.g. http://nas:2222")
	}
	if dir := os.Getenv("CREDENTIALS_DIRECTORY"); c.token == "" && dir != "" {
		root, err := os.OpenRoot(filepath.Clean(dir))
		if err != nil {
			return c, fmt.Errorf("open credentials: %w", err)
		}
		// note: read-only; a close error cannot lose data.
		defer func() { _ = root.Close() }()
		raw, err := root.ReadFile("token")
		if err != nil {
			return c, fmt.Errorf("read token: %w", err)
		}
		c.token = strings.TrimSpace(string(raw))
	}
	if c.token == "" || c.pin == "" {
		return c, errors.New("RAYMON_TOKEN and RAYMON_PIN are required")
	}
	return c, nil
}

// fetchCert downloads the server's agent certificate and accepts it only if it
// matches the pin, so the download itself does not need to be trusted.
func fetchCert(ctx context.Context, server *url.URL, pin string) (*x509.Certificate, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	// note: cancels only the download.
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.Scheme+"://"+server.Host+certPath, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	// note: the download needs no trust of its own, the pin below decides.
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch certificate: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err := errors.Join(err, resp.Body.Close()); err != nil {
		return nil, fmt.Errorf("read certificate: %w", err)
	}
	block, _ := pem.Decode(raw)
	if resp.StatusCode != http.StatusOK || block == nil {
		return nil, fmt.Errorf("no certificate at %s: %s", certPath, resp.Status)
	}
	sum := sha256.Sum256(block.Bytes)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), pin) {
		return nil, errors.New("server certificate does not match RAYMON_PIN")
	}
	return x509.ParseCertificate(block.Bytes)
}

type sender struct {
	client *http.Client
	url    string
	token  string
}

// newSender trusts exactly cert, ignores proxy variables and never follows redirects.
//
// why: each of those would let something other than our server receive the token.
func newSender(host string, cert *x509.Certificate, token string) *sender {
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	return &sender{
		url:   "https://" + net.JoinHostPort(host, agentPort) + reportPath,
		token: token,
		client: &http.Client{
			Timeout: time.Minute,
			Transport: &http.Transport{
				ForceAttemptHTTP2: true,
				IdleConnTimeout:   2 * reportInterval,
				TLSClientConfig: &tls.Config{
					MinVersion:       tls.VersionTLS13,
					CurvePreferences: []tls.CurveID{tls.SecP384r1MLKEM1024},
					RootCAs:          roots,
					ServerName:       serverName,
				},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (s *sender) send(ctx context.Context, r report) (response, error) {
	var out response
	body, err := json.Marshal(r)
	if err != nil {
		return out, fmt.Errorf("encode report: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return out, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return out, fmt.Errorf("send report: %w", err)
	}
	// note: read to the end and closed so the connection is reused.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err := errors.Join(err, resp.Body.Close()); err != nil {
		return out, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("server answered %s", resp.Status)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("decode response: %w", err)
	}
	return out, nil
}

func run(ctx context.Context, log *slog.Logger) error {
	if reportEveryErr != nil {
		log.Warn("invalid report interval", "value", reportEvery, "err", reportEveryErr)
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	hostname, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("hostname: %w", err)
	}
	stateDir := stateDirectory()
	if stateDir != "" {
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			log.Warn("state directory unusable, nothing survives a restart", "err", err)
		}
	}
	// beat marks the agent as healthy now.
	beat := func() {
		if err := writeAtomic(healthPath(), nil, false); err != nil {
			log.Warn("write health marker", "err", err)
		}
	}
	beat()

	var collect *collector
	var wg sync.WaitGroup
	// note: registered before wg.Wait, so it runs after it (LIFO): the collector
	// has stopped and its last result is in the queue.
	defer func() { collect.save() }()
	// note: the collector goroutine is owned by run, exits when ctx ends and is
	// awaited by the deferred Wait, so no smartctl outlives the agent.
	// why: a slow disk must not delay the 30 s report.
	defer wg.Wait()
	// note: registered after Wait, so it runs before it (LIFO).
	// why: an early error return must stop the loop, or Wait blocks forever and
	// the service manager never restarts the agent.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if path, err := exec.LookPath("smartctl"); err != nil {
		log.Warn("smartctl not found, no disk data will be sent (install smartmontools)")
	} else {
		collect = newCollector(smartctl(path), log)
		if stateDir != "" {
			collect.restore(stateDir)
		}
		wg.Go(func() { collect.loop(ctx) })
	}

	sample := &sampler{fsys: os.DirFS("/"), log: log}
	// note: a first sample primes the CPU and network counters.
	if err := sample.fill(&metrics{}, time.Now()); err != nil {
		return err
	}
	var out *sender
	// note: the first report goes out early so a new system shows up at once.
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop() // runs first (LIFO); its order is irrelevant here
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		timer.Reset(reportInterval)
		if out == nil {
			// note: retried until it works: the server may start after the agent.
			cert, err := fetchCert(ctx, cfg.server, cfg.pin)
			if err != nil {
				log.Warn("server not ready", "err", err)
				collect.save()
				continue
			}
			out = newSender(cfg.server.Hostname(), cert, cfg.token)
		}

		r := report{Metrics: metrics{Hostname: hostname}}
		if err := sample.fill(&r.Metrics, time.Now()); err != nil {
			log.Warn("sample", "err", err)
		}
		r.Metrics.RootTotal, r.Metrics.RootUsed = sample.rootUsage(cfg.root)
		if collect != nil {
			r.Metrics.DiskSpace = sample.diskSpace(cfg.root, collect.diskList())
			r.Snapshots, r.Results = collect.pending(maxReportData)
			r.Progress = collect.selfTests()
		}
		// note: lets the server correct a wrong clock on this machine.
		r.SentAt = time.Now().Unix()
		answer, err := out.send(ctx, r)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("report not delivered", "err", err)
			}
			collect.save()
			continue
		}
		beat()
		if collect != nil {
			collect.delivered(r.Snapshots, r.Results)
			collect.selfTestsDelivered(r.Progress)
			collect.settle()
			collect.accept(answer)
		}
	}
}
