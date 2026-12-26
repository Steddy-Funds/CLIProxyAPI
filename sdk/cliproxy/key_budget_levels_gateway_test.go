package cliproxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
)

type fakeProviders struct {
	proxyURL, certFile    string
	claudeUsed, codexUsed atomic.Int64
	usageReads            atomic.Int64
	claudeCalls           atomic.Int64
	noFreeReset           atomic.Bool
	codexTellsZeroResets  atomic.Bool
	claudeSays, codexSays atomic.Int32
	accountOnHold         atomic.Bool
	resets                fakeResets
	instead               http.HandlerFunc
	mainAsked             atomic.Value
	opensAt               time.Time
}

func fakeProvidersBehindAProxy(t *testing.T) *fakeProviders {
	t.Helper()
	fake := &fakeProviders{certFile: filepath.Join(t.TempDir(), "fake-providers.pem"), opensAt: time.Now().Add(5 * 24 * time.Hour).Truncate(time.Second)}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"api.anthropic.com", "platform.claude.com", "chatgpt.com", "auth.openai.com", "oauth2.googleapis.com", "daily-cloudcode-pa.googleapis.com"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	certificate, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(fake.certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate}), 0o600); err != nil {
		t.Fatal(err)
	}

	providers := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fake.instead != nil {
			fake.instead(w, r)
			return
		}
		fake.answer(w, r)
	}))
	providers.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{certificate}, PrivateKey: key}}}
	providers.EnableHTTP2 = true
	providers.StartTLS()
	t.Cleanup(providers.Close)

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.NotFound(w, r)
			return
		}
		provider, errDial := net.Dial("tcp", providers.Listener.Addr().String())
		if errDial != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = provider.Close() }()
		client, _, errHijack := http.NewResponseController(w).Hijack()
		if errHijack != nil {
			return
		}
		defer func() { _ = client.Close() }()
		_, _ = io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n")
		go func() {
			_, _ = io.Copy(provider, client)
			_ = provider.Close()
		}()
		_, _ = io.Copy(client, provider)
	}))
	t.Cleanup(proxy.Close)
	fake.proxyURL = proxy.URL
	return fake
}

func (f *fakeProviders) answer(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/reset_rate_limits") {
		f.resets.redeem(w, r, body)
		return
	}
	if websocket.IsWebSocketUpgrade(r) {
		f.useTheLimitUpInTheSecondTurn(w, r)
		return
	}
	inFiveDays := time.Now().Add(5 * 24 * time.Hour)
	switch r.URL.Path {
	case "/v1/messages":
		if f.refuses(w, f.claudeSays.Load(), true) {
			return
		}
	case "/backend-api/codex/responses", "/backend-api/codex/responses/compact":
		if f.refuses(w, f.codexSays.Load(), false) {
			return
		}
	}
	switch r.URL.Path {
	case "/v1/oauth/token", "/oauth/token":
		reason := "Refresh token not found or invalid"
		if f.accountOnHold.Load() {
			reason = "account_on_hold"
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":"invalid_grant","error_description":%q}`, reason)
	case "/api/oauth/usage":
		f.usageReads.Add(1)
		freeResets := 1
		if f.noFreeReset.Load() {
			freeResets = 0
		}
		_, _ = fmt.Fprintf(w, `{"seven_day":{"utilization":%d,"resets_at":%q},"cedar_ember":{"eligible":true,"next_grant_id":"grant-1","grants":[{"id":"grant-1","resets_left":%d,"usable_now":true,"clears":["seven_day"]}]}}`, f.claudeUsed.Load(), inFiveDays.Format(time.RFC3339), freeResets)
	case "/backend-api/wham/usage":
		f.usageReads.Add(1)
		freeResets := ""
		if f.codexTellsZeroResets.Load() {
			freeResets = `,"rate_limit_reset_credits":{"available_count":0}`
		}
		_, _ = fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":%d,"limit_window_seconds":604800,"reset_at":%d}}%s}`, f.codexUsed.Load(), inFiveDays.Unix(), freeResets)
	case "/v1/messages":
		f.claudeCalls.Add(1)
		_, _ = io.WriteString(w, claudeAnswer)
	default:
		http.NotFound(w, r)
	}
}

const (
	aLoginServes = iota
	aLoginIsUsedUp
	aLoginIsSignedOut
	aLoginFails
	aLoginIsUsedUpWithNoTime
	aLoginIsUsedUpAsTheStreamOpens
	aLoginIsUsedUpInMidStream
)

func (f *fakeProviders) refuses(w http.ResponseWriter, says int32, claude bool) bool {
	switch says {
	case aLoginIsUsedUp:
		f.sayTheLimitIsUsedUp(w, claude)
	case aLoginIsUsedUpWithNoTime:
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`)
	case aLoginIsUsedUpAsTheStreamOpens, aLoginIsUsedUpInMidStream:
		w.Header().Set("Content-Type", "text/event-stream")
		if says == aLoginIsUsedUpInMidStream {
			_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\"}}\n\nevent: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"half an ans\"}\n\n")
			_ = http.NewResponseController(w).Flush()
		}
		_, _ = fmt.Fprintf(w, "event: response.failed\ndata: %s\n\n", f.usedUpInAStream())
	case aLoginIsSignedOut:
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"Invalid authentication credentials"}}`)
	case aLoginFails:
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"Internal server error"}}`)
	}
	return says != aLoginServes
}

func (f *fakeProviders) usedUpInAStream() string {
	return fmt.Sprintf(`{"type":"response.failed","response":{"id":"r1","status":"failed","error":{"type":"usage_limit_reached","code":"usage_limit_reached","message":"The usage limit has been reached","resets_at":%d,"resets_in_seconds":%d}}}`, f.opensAt.Unix(), int(time.Until(f.opensAt).Seconds()))
}

func (f *fakeProviders) useTheLimitUpInTheSecondTurn(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	for _, answer := range []string{`{"type":"response.completed","response":{"id":"r1","output":[]}}`, f.usedUpInAStream()} {
		if _, _, err = conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"r1"}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(answer))
	}
	_, _, _ = conn.ReadMessage()
}

func (f *fakeProviders) sayTheLimitIsUsedUp(w http.ResponseWriter, claude bool) {
	seconds := int(time.Until(f.opensAt).Seconds())
	if !claude {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprintf(w, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"pro","resets_at":%d,"resets_in_seconds":%d}}`, f.opensAt.Unix(), seconds)
		return
	}
	for name, value := range map[string]string{"status": "rejected", "reset": fmt.Sprint(f.opensAt.Unix()), "representative-claim": "seven_day", "7d-status": "rejected", "7d-reset": fmt.Sprint(f.opensAt.Unix()), "7d-utilization": "1.0"} {
		w.Header().Set("Anthropic-Ratelimit-Unified-"+name, value)
	}
	w.Header().Set("Retry-After", fmt.Sprint(seconds))
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit. Please try again later."}}`)
}

func (f gatewayFiles) addLogin(t *testing.T, provider, email, proxyURL string, disabled bool) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(f.dir, "auths"), 0o700); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf(`{"type":%q,"email":%q,"access_token":"made-up-token","refresh_token":"made-up-refresh-token","expired":%q,"proxy_url":%q,"priority":9,"disabled":%t}`,
		provider, email, time.Now().Add(240*time.Hour).Format(time.RFC3339), proxyURL, disabled)
	if err := os.WriteFile(filepath.Join(f.dir, "auths", provider+"-"+email+".json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (g *gateway) provider(name string) ojson.Result {
	return g.status("client-manager").Get(`providers.#(provider=="` + name + `")`)
}

func (g *gateway) login(provider, masked string) ojson.Result {
	return g.provider(provider).Get(`logins.#(login=="` + masked + `")`)
}

func (g *gateway) levelIs(provider, masked, percent string) func() bool {
	return func() bool { return g.login(provider, masked).Get("used_percent").Raw == percent }
}

func (g *gateway) expect(where string, shown ojson.Result, want map[string]string) {
	g.t.Helper()
	for field, value := range want {
		if got := shown.Get(field).Raw; got != value {
			g.t.Errorf("%s: %s is %s, want %s in %s", where, field, got, value, shown.Raw)
		}
	}
}

func TestGatewayReadsLevelsAndLearnsWhatAPercentIsWorth(t *testing.T) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		t.Skip("SSL_CERT_FILE isn't read here, so the gateway can't trust the fake providers")
	}
	t.Parallel()
	const (
		usdPerCall     = 60
		usdPerMillion  = usdPerCall * 1000
		calls          = 5
		points         = 10
		learnedPercent = calls * usdPerCall / points
	)
	fake := fakeProvidersBehindAProxy(t)
	fake.claudeUsed.Store(20)
	fake.codexUsed.Store(7)
	keysOnly, _ := fakeUpstream(t)
	files := gatewayIn(t, keysOnly, "")
	files.env = []string{"SSL_CERT_FILE=" + fake.certFile}
	files.addLogin(t, "claude", "anna@example.com", fake.proxyURL, false)
	files.addLogin(t, "claude", "bert@example.com", fake.proxyURL, true)
	files.addLogin(t, "codex", "carl@example.com", fake.proxyURL, false)
	pollAtOnceInto := func(logDir string) {
		files.write(t, keysOnly, files.block()+fmt.Sprintf(`  prices:
    claude-opus-5-5: {input: %d, output: 0, cache-read: 0}
observability:
  usage:
    history: {enabled: true, dir: %s}
`, usdPerMillion, filepath.Join(files.dir, logDir)))
	}
	pollAtOnceInto("history-1")
	g := files.start(t)

	anna, bert, carl := "a…@example.com", "b…@example.com", "c…@example.com"
	shown := func() string { return g.status("client-manager").Raw + "\n" + g.log.String() }
	eventually(t, "the first poll's levels are shown", g.levelIs("claude", anna, "20"), shown)
	eventually(t, "the rates know the first poll", func() bool { return g.login("claude", anna).Get("usd_per_percent").Type == ojson.Number }, shown)
	g.expect("a Claude login before its first block", g.login("claude", anna), map[string]string{
		"enabled": "true", "usd_per_percent": "28", "outside_use": "0", "free_resets": "1", "free_reset_expires_at": "null", "redeem_blocked": `"no_organization_id"`,
	})
	g.expect("a disabled login", g.login("claude", bert), map[string]string{
		"enabled": "false", "used_percent": "null", "free_resets": "null",
	})
	g.expect("a Codex login whose free resets weren't told", g.login("codex", carl), map[string]string{
		"enabled": "true", "used_percent": "7", "usd_per_percent": "null", "outside_use": "null", "free_resets": "null",
	})
	status := g.status("client-manager")
	if status.Get("levels_stale").Raw != "false" || status.Get("levels_read_at").Type != ojson.String {
		t.Errorf("the age of the levels: %s", status.Raw)
	}
	if reads := fake.usageReads.Load(); reads != 2 {
		t.Errorf("the first poll made %d reads, want one for each enabled login", reads)
	}
	if own := g.status("client-product"); own.Get("providers.#").Int() == 0 || strings.Contains(own.Raw, "example.com") {
		t.Errorf("a key that is no manager sees %s", own.Raw)
	}

	for range calls {
		g.mustCall("/v1/messages", "client-product", claudeCall, nil)
	}
	eventually(t, "the calls are charged", func() bool { return g.used("product").Get("today.usd").Float() == calls*usdPerCall }, shown)
	eventually(t, "the file watcher runs", func() bool { return strings.Contains(g.log.String(), "file watcher started") })
	fake.claudeUsed.Add(points)
	fake.codexTellsZeroResets.Store(true)
	pollAtOnceInto("history-2")
	learned := map[string]string{"usd_per_percent": fmt.Sprint(learnedPercent), "outside_use": "0", "used_percent": "30"}
	checked := map[string]string{"error_check.good": "1", "error_check.blocks": "1", "error_check.needed": "9", "error_check.outside_use": "0", "error_check.failing_since": "null"}
	eventually(t, "the block is learned from", func() bool {
		return g.login("claude", anna).Get("usd_per_percent").Raw == learned["usd_per_percent"]
	}, shown)
	g.expect("a Claude login after a block", g.login("claude", anna), learned)
	g.expect("the check after a block", g.provider("claude"), checked)
	g.expect("a Codex login told to have no free reset", g.login("codex", carl), map[string]string{"free_resets": "0", "free_reset_expires_at": "null"})

	g.end(syscall.SIGTERM)
	again := files.start(t)
	eventually(t, "the levels are back from the log", again.levelIs("claude", anna, "30"))
	eventually(t, "the rate is back", func() bool {
		return again.login("claude", anna).Get("usd_per_percent").Raw == learned["usd_per_percent"]
	}, func() string { return again.status("client-manager").Raw })
	again.expect("the check after a restart", again.provider("claude"), checked)
	again.expect("a Codex login after a restart", again.login("codex", carl), map[string]string{"free_resets": "0"})

	for _, output := range []string{g.log.String(), again.log.String(), status.Raw, again.status("client-manager").Raw} {
		if strings.Contains(output, "panic") || strings.Contains(output, "made-up-token") {
			t.Errorf("a panic or a token in\n%s", output)
		}
	}
	for _, email := range []string{"anna@", "bert@", "carl@"} {
		if shown := again.status("client-manager").Raw; strings.Contains(shown, email) {
			t.Errorf("a full email in %s", shown)
		}
	}
}
