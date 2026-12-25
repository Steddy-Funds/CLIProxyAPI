package cliproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const meteredLogin = "claude-a.json"

type meteredUpstream struct {
	coreauth.ProviderExecutor
	used     atomic.Int64
	resetsAt time.Time
}

func (*meteredUpstream) Identifier() string { return "claude" }

func (u *meteredUpstream) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	body := `{"five_hour":null,"seven_day":{"utilization":` + strconv.FormatInt(u.used.Load(), 10) + `,"resets_at":"` + u.resetsAt.Format(time.RFC3339) + `"}}`
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

type meteredGateway struct {
	*Service
	t         *testing.T
	upstream  *meteredUpstream
	index     string
	dashboard *gin.Engine
}

func dashboardOutsideTheBubble() (*management.Handler, *gin.Engine) {
	handler, routes := management.NewHandlerWithoutConfigFilePath(&config.Config{}, nil), gin.New()
	routes.PATCH("/credentials/status", handler.PatchAuthFileStatus)
	return handler, routes
}

func startMeteredGateway(t *testing.T, dir string, upstream *meteredUpstream) *meteredGateway {
	t.Helper()
	if errStore := kvstore.ConfigureLocal(true, filepath.Join(dir, "kv.db")); errStore != nil {
		t.Fatal(errStore)
	}
	authFile := filepath.Join(dir, meteredLogin)
	if errWrite := os.WriteFile(authFile, []byte(`{"type":"claude","access_token":"test-token"}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(upstream)
	login, errRegister := manager.Register(t.Context(), &coreauth.Auth{
		ID: meteredLogin, FileName: meteredLogin, Provider: "claude", Status: coreauth.StatusActive,
		Attributes: map[string]string{"path": authFile},
		Metadata:   map[string]any{"type": "claude", "email": "a@example.com", "access_token": "test-token"},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	block := internalconfig.DefaultKeyBudgetsConfig()
	block.NamesFile = filepath.Join(dir, "names.json")
	usdPerMillion := 1.0
	block.Prices = map[string]internalconfig.ModelPrice{"claude-opus-5-5": {Input: &usdPerMillion}}
	block.Keys = []internalconfig.KeyBudgetKey{{Name: "product", Mode: internalconfig.KeyBudgetModeFree}, {Name: "manager", Mode: internalconfig.KeyBudgetModeControl}}
	cfg := &config.Config{KeyBudgets: &block}
	cfg.AuthDir = dir
	cfg.UsageHistory.Enabled = true

	g := &meteredGateway{
		Service: &Service{cfg: cfg, coreManager: manager, usageManager: usage.NewManager(1)},
		t:       t, upstream: upstream, index: login.EnsureIndex(),
	}
	t.Cleanup(g.stop)
	g.usageManager.Start(context.Background())
	g.usageHistory = g.newUsageHistory()
	g.keyBudgets = g.newKeyBudgets()
	g.applyKeyBudgetsConfig(cfg)
	g.startKeyBudgetRates()
	synctest.Wait()
	g.applyUsageHistoryConfig(cfg)
	return g
}

func (g *meteredGateway) stop() {
	g.t.Helper()
	if errShutdown := g.Shutdown(context.Background()); errShutdown != nil {
		g.t.Fatal(errShutdown)
	}
}

func (g *meteredGateway) points(count int, usdPerPoint float64) {
	for range count {
		g.usageManager.Publish(context.Background(), usage.Record{
			Provider: "claude", Model: "claude-opus-5-5", APIKey: "test-key", AuthID: meteredLogin, AuthIndex: g.index,
			Detail: usage.Detail{InputTokens: int64(usdPerPoint * 1e6)},
		})
		g.upstream.used.Add(1)
		g.untilRead()
	}
}

func (g *meteredGateway) untilRead() {
	const endpointIsAskedWithin = 35 * time.Minute
	time.Sleep(endpointIsAskedWithin)
	synctest.Wait()
}

func (g *meteredGateway) disable(disabled bool) {
	g.t.Helper()
	answer := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPatch, "/credentials/status", strings.NewReader(`{"name":"`+meteredLogin+`","disabled":`+strconv.FormatBool(disabled)+`}`))
	request.Header.Set("Content-Type", "application/json")
	g.dashboard.ServeHTTP(answer, request)
	if answer.Code != http.StatusOK {
		g.t.Fatalf("disabled=%v: %d %s", disabled, answer.Code, answer.Body)
	}
}

func (g *meteredGateway) claude() ojson.Result {
	g.t.Helper()
	encoded, errMarshal := json.Marshal(g.keyBudgets.Report("manager"))
	if errMarshal != nil {
		g.t.Fatal(errMarshal)
	}
	return ojson.ParseBytes(encoded).Get(`providers.#(provider=="claude")`)
}

func (g *meteredGateway) want(when string, blocks int64, usdPerPercent float64) {
	g.t.Helper()
	claude := g.claude()
	if !claude.Exists() {
		encoded, _ := json.Marshal(g.keyBudgets.Report("manager"))
		g.t.Fatalf("%s: no claude in %s", when, encoded)
	}
	if claude.Get("error_check.blocks").Int() != blocks || claude.Get("logins.0.usd_per_percent").Float() != usdPerPercent {
		g.t.Fatalf("%s: want %d blocks and $%v a percent, got %s", when, blocks, usdPerPercent, claude.Raw)
	}
}

func TestALoginDisabledInTheDashboardBetweenTwoPollsTeachesNothing(t *testing.T) {
	handler, dashboard := dashboardOutsideTheBubble()
	synctest.Test(t, func(t *testing.T) {
		g := startMeteredGateway(t, t.TempDir(), &meteredUpstream{resetsAt: time.Now().Add(6 * 24 * time.Hour)})
		handler.SetConfig(g.cfg)
		handler.SetAuthManager(g.coreManager)
		g.dashboard = dashboard
		g.untilRead()
		g.points(8, 30)
		g.want("before the spell", 0, 28)

		g.disable(true)
		if login := g.claude().Get("logins.0"); login.Get("enabled").Bool() || login.Get("used_percent").Int() != 8 {
			t.Errorf("while it is off: %s", login.Raw)
		}
		const usedElsewhereMeanwhile = 2
		g.upstream.used.Add(usedElsewhereMeanwhile)
		g.disable(false)
		if login := g.claude().Get("logins.0"); !login.Get("enabled").Bool() || login.Get("used_percent").Int() != 8 {
			t.Errorf("back on, before the next poll: %s", login.Raw)
		}

		g.points(10, 30)
		g.want("nine points after the first reading since", 0, 28)
		g.points(1, 30)
		g.want("ten points after it", 1, 30)
	})
}

func TestALoginRemovedAndAddedAgainBetweenTwoPollsTeachesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := startMeteredGateway(t, t.TempDir(), &meteredUpstream{resetsAt: time.Now().Add(6 * 24 * time.Hour)})
		g.untilRead()
		g.points(8, 30)
		login, _ := g.coreManager.GetByID(meteredLogin)
		g.coreManager.Remove(t.Context(), meteredLogin)
		const usedElsewhereMeanwhile = 2
		g.upstream.used.Add(usedElsewhereMeanwhile)
		if _, errRegister := g.coreManager.Register(t.Context(), login); errRegister != nil {
			t.Fatal(errRegister)
		}
		g.points(10, 30)
		g.want("nine points after the first reading since", 0, 28)
	})
}

func TestTheRatesSurviveARestartOfTheService(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir, upstream := t.TempDir(), &meteredUpstream{resetsAt: time.Now().Add(6 * 24 * time.Hour)}
		g := startMeteredGateway(t, dir, upstream)
		g.untilRead()
		g.points(15, 30)
		g.want("before the restart", 1, 30)
		g.stop()

		g = startMeteredGateway(t, dir, upstream)
		if usd, known := g.keyBudgets.Neighbours().Rates.PerPercent(g.index, keybudget.Window7d); !known || usd != 30 {
			t.Fatalf("before the first poll: %v %v", usd, known)
		}
		g.points(5, 30)
		g.want("the block that was open closes", 2, 30)
	})
}

func TestATimeForTheRatesAppliesWithoutARestartAndSwitchesNothingOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := startMeteredGateway(t, t.TempDir(), &meteredUpstream{resetsAt: time.Now().Add(6 * 24 * time.Hour)})
		g.untilRead()
		g.points(100, 57)
		g.want("after ten blocks", 10, 57)
		if claude := g.claude(); !claude.Get("enforcing").Bool() || claude.Get("rates_since").Raw != "null" {
			t.Fatalf("before the setting: %s", claude.Raw)
		}

		changed := *g.cfg
		block := *g.cfg.KeyBudgets
		at := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
		block.RatesSince = map[string]string{"claude": at.Format(time.RFC3339)}
		changed.KeyBudgets = &block
		g.applyKeyBudgetsConfig(&changed)
		g.want("announced", 10, 57)
		if claude := g.claude(); claude.Get("rates_since").String() != at.Format(time.RFC3339) {
			t.Fatalf("the status doesn't say it: %s", claude.Raw)
		}

		time.Sleep(2*time.Hour + time.Second)
		g.untilRead()
		g.want("from its time on", 0, 28)
		if claude := g.claude(); !claude.Get("enforcing").Bool() || claude.Get("error_check.failing_since").Raw != "null" {
			t.Fatalf("the provider no longer enforces, or its check fails: %s", claude.Raw)
		}
	})
}

func TestBudgetsSwitchedOffAndOnBetweenTwoPollsCutTheOpenBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := startMeteredGateway(t, t.TempDir(), &meteredUpstream{resetsAt: time.Now().Add(6 * 24 * time.Hour)})
		g.untilRead()
		g.points(8, 30)
		without := *g.cfg
		without.KeyBudgets = nil
		g.applyKeyBudgetsConfig(&without)
		const uncounted = 2
		g.upstream.used.Add(uncounted)
		g.applyKeyBudgetsConfig(g.cfg)
		g.points(10, 30)
		g.want("nine points after the first reading since", 0, 28)
	})
}
