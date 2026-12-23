// Package smartalert sends a webhook notification when a disk's SMART
// status transitions to failed: the disk's own health state, which no
// application error log reflects.
package smartalert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// ErrBlockedTarget is returned (wrapped) when a webhook target is a loopback, link-local,
// unspecified, multicast or cloud-metadata address.
var ErrBlockedTarget = errors.New("webhook target address is not allowed")

// metadataV6 is AWS's IPv6 instance-metadata endpoint, which is a unique-local (private) address
// and so is not caught by the link-local check.
var metadataV6 = netip.MustParseAddr("fd00:ec2::254")

// blockedAddr reports whether ip must never be a webhook destination.
//
// note: blocks loopback (127.0.0.0/8, ::1), unspecified (0.0.0.0, ::), link-local unicast
// (169.254.0.0/16 incl. the 169.254.169.254 metadata service, fe80::/10), multicast and the AWS IPv6
// metadata address. Private RFC1918/ULA ranges stay ALLOWED on purpose.
// why: a webhook must not become an SSRF primitive against the host's own loopback services
// (the collector's trigger port, the server's API) or cloud metadata; but self-hosted
// Slack-compatible gateways legitimately live on the LAN, so private ranges are permitted.
// IPv4-mapped IPv6 addresses are unmapped first so ::ffff:127.0.0.1 cannot slip through.
func blockedAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip == metadataV6
}

// ValidateURL checks that raw is an http(s) URL with a host that is not a blocked literal address.
//
// note: only literal IPs and "localhost" names are decidable statically; any other host name is
// resolved at dial time and checked there (see dialControl), which also defeats DNS rebinding.
// why: lets the settings page reject an obviously dangerous webhook on save instead of failing
// silently at the first alert; Send enforces the same rule again at connect time.
func ValidateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("smartalert: parse webhook url: %w", unwrapURLError(err))
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("smartalert: webhook url must use http or https")
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("smartalert: webhook url has no host")
	}
	lower := strings.ToLower(strings.TrimSuffix(host, "."))
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return fmt.Errorf("smartalert: %w: %s", ErrBlockedTarget, "localhost")
	}
	if ip, perr := netip.ParseAddr(host); perr == nil && blockedAddr(ip) {
		return fmt.Errorf("smartalert: %w: %s", ErrBlockedTarget, ip)
	}
	return nil
}

// DialGuard is the net.Dialer.Control signature: it runs after name resolution, with the exact IP:port about to be connected.
type DialGuard func(network, address string, c syscall.RawConn) error

// guardDial refuses to connect to a blocked address.
//
// note: address is always "ip:port" with a resolved IP at this point, so netip.ParseAddrPort cannot
// fail for a TCP dial; a parse failure is refused rather than allowed.
// why: checking the dialed IP (not the URL host) is what defeats DNS names that resolve to
// loopback and DNS-rebinding between a validation lookup and the real connect.
func guardDial(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || blockedAddr(ap.Addr()) {
		return fmt.Errorf("%w: %s", ErrBlockedTarget, address)
	}
	return nil
}

// dialControl is the guard installed on the webhook client's dialer.
//
// note: package-level, replaced only through OverrideDialGuard and restored by its returned func.
// why: unit tests of callers (ingest) deliver to httptest servers on loopback, which the
// production guard correctly refuses.
var dialControl DialGuard = guardDial

// OverrideDialGuard swaps the dial guard and returns the func restoring the previous one.
//
// note: NOT safe to call while a Send is in flight; test setup only.
// why: the only way for tests to reach a loopback httptest server through Send.
func OverrideDialGuard(g DialGuard) (restore func()) {
	old := dialControl
	dialControl = g
	return func() { dialControl = old }
}

// requestTimeout bounds one whole webhook request (connect, TLS, send, response).
//
// note: package-level, replaced only through OverrideTimeout and restored by its returned func.
// why: a hung receiver must not wedge the ingest scan for long, and tests of a hung receiver must not
// wait the production 10 seconds.
var requestTimeout = 10 * time.Second

// OverrideTimeout swaps the whole-request timeout and returns the func restoring the previous one.
//
// note: NOT safe to call while a Send is in flight; test setup only.
// why: the only way for tests to exercise the timeout path quickly and deterministically.
func OverrideTimeout(d time.Duration) (restore func()) {
	old := requestTimeout
	requestTimeout = d
	return func() { requestTimeout = old }
}

// clock supplies the alert's occurred_at time.
//
// note: package-level, replaced only through OverrideClock and restored by its returned func.
// why: tests assert the exact timestamp of each delivery instead of a time window.
var clock = time.Now

// OverrideClock swaps the time source and returns the func restoring the previous one.
//
// note: NOT safe to call while a Send is in flight; test setup only.
// why: makes occurred_at exact and distinct per delivery without sleeping.
func OverrideClock(c func() time.Time) (restore func()) {
	old := clock
	clock = c
	return func() { clock = old }
}

// payload is deliberately generic JSON (not tied to any specific webhook
// provider's schema) — a Slack/Discord/Gitea/generic-HTTP-sink webhook can
// all consume "text" directly or template around the structured fields.
type payload struct {
	Text       string `json:"text"`
	DiskID     string `json:"disk_id"`
	Model      string `json:"model"`
	OccurredAt int64  `json:"occurred_at"`
}

// Send POSTs a JSON alert to webhookURL that diskID (model) just
// transitioned to a failed SMART status. A no-op if webhookURL is empty —
// callers don't need their own enabled/disabled branch.
func Send(ctx context.Context, webhookURL, diskID, model string) error {
	if webhookURL == "" {
		return nil
	}
	return post(ctx, webhookURL, fmt.Sprintf("raymontool: SMART FAILURE on %s (%s) — overall health check: FAILED", diskID, model), diskID, model)
}

// SendTest delivers a clearly labelled test notification to webhookURL.
//
// note: same payload shape and dial guard as Send, different text.
// why: a test worded like a real failure raises false alarms in chat and paging receivers.
func SendTest(ctx context.Context, webhookURL string) error {
	return post(ctx, webhookURL, "raymontool: TEST notification — no disk has failed", "raymontool-test", "Webhook test notification")
}

func post(ctx context.Context, webhookURL, text, diskID, model string) error {
	now := clock().Unix()
	// note: json.Marshal's error is deliberately ignored.
	// why: payload holds only strings and an int64, which encoding/json can
	// always encode (invalid UTF-8 is replaced, never rejected), so the error
	// is unreachable.
	body, _ := json.Marshal(payload{
		Text:       text,
		DiskID:     diskID,
		Model:      model,
		OccurredAt: now,
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("smartalert: build request: %w", unwrapURLError(err))
	}
	req.Header.Set("Content-Type", "application/json")

	// note: Proxy is nil and redirects are not followed.
	// why: a proxy would make the guarded dial target the proxy, not the webhook; a 3xx answer could
	// bounce the request to an internal address after validation, so it is returned as-is and
	// counted as a failed delivery by the status check below.
	dialer := &net.Dialer{Timeout: 5 * time.Second, Control: dialControl}
	client := http.Client{
		Timeout:       requestTimeout,
		Transport:     &http.Transport{DialContext: dialer.DialContext, Proxy: nil, TLSHandshakeTimeout: 5 * time.Second, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("smartalert: post to %s: %w", redactedTarget(req.URL), unwrapURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 300 {
		return fmt.Errorf("smartalert: webhook returned status %d", resp.StatusCode)
	}
	return nil
}

// redactedTarget returns only scheme://host of u for error messages.
//
// note: path, query and userinfo are dropped.
// why: webhook URLs (Slack, Discord, Gitea...) carry their secret in the path
// or query, and these errors flow into the logs via lib.ReportError.
func redactedTarget(u *url.URL) string {
	return u.Scheme + "://" + u.Host
}

// unwrapURLError strips the *url.Error wrapper net/http puts around transport
// failures, which would otherwise re-embed the full webhook URL (secret
// included) in the error text; the underlying cause is kept for errors.Is/As.
//
// note: errors.As target is *url.Error, which is what http.Client.Do and
// http.NewRequestWithContext return for URL problems; a non-matching error is
// returned unchanged, so no type-assertion panic is possible.
// why: keeps the cause (timeout, refused, context cancelled) without the URL.
func unwrapURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}
