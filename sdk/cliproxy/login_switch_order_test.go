package cliproxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type pausingStore struct {
	coreauth.Store
	pauseNext atomic.Bool
	saving    chan struct{}
	goOn      chan struct{}
	resumed   sync.Once
}

func (s *pausingStore) resume() {
	s.resumed.Do(func() { close(s.goOn) })
}

func (s *pausingStore) Save(ctx context.Context, auth *coreauth.Auth) (string, error) {
	if s.pauseNext.CompareAndSwap(true, false) {
		close(s.saving)
		<-s.goOn
	}
	return s.Store.Save(ctx, auth)
}

func closesSoon(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("still waiting: %s", what)
	}
}

func TestALoginSwitchedWhileAnotherEditOfItIsAnsweredStaysSwitched(t *testing.T) {
	const (
		fieldsRoute = "/v8/management/credentials/fields"
		statusRoute = "/v8/management/credentials/status"
	)
	for _, edit := range []struct {
		name, fields string
		want         map[string]string
	}{
		{"priorities, as a rebalancer sends them", `"priority":7`, map[string]string{"priority": "7"}},
		{"note, priority and proxy", `"note":"made up","priority":7,"proxy_url":"http://127.0.0.1:1"`, map[string]string{"note": "made up", "priority": "7", "proxy_url": "http://127.0.0.1:1"}},
	} {
		for _, off := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, switched off %t", edit.name, off), func(t *testing.T) {
				t.Setenv("MANAGEMENT_PASSWORD", "")
				dir := t.TempDir()
				files := sdkauth.NewFileTokenStore()
				files.SetBaseDir(dir)
				store := &pausingStore{Store: files, saving: make(chan struct{}), goOn: make(chan struct{})}
				t.Cleanup(store.resume)
				service, manager, _ := newIssue8556Service(t, dir, store)

				path := filepath.Join(dir, "claude-switched.json")
				registered := synthesizeIssue8556Snapshot(t, dir, path, fmt.Sprintf(`{"type":"claude","email":"one@example.com","access_token":"made-up","disabled":%t}`, !off))
				id := registered.ID
				models := GlobalModelRegistry()
				models.UnregisterClient(id)
				t.Cleanup(func() { models.UnregisterClient(id) })
				if _, err := manager.Register(coreauth.WithSkipPersist(context.Background()), registered); err != nil {
					t.Fatal(err)
				}
				service.completeModelRegistrationForAuth(context.Background(), registered.Clone())
				if served := len(models.GetModelsForClient(id)) > 0; served != off {
					t.Fatalf("before the switch: offers models %t, want %t", served, off)
				}

				handler := management.NewHandlerWithoutConfigFilePath(&internalconfig.Config{AuthDir: dir}, manager)
				router := gin.New()
				router.PATCH(fieldsRoute, handler.PatchAuthFileFields)
				router.PATCH(statusRoute, handler.PatchAuthFileStatus)
				patch := func(route, fields string) {
					recorder := httptest.NewRecorder()
					router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPatch, route, strings.NewReader(fmt.Sprintf(`{"name":%q,%s}`, id, fields))))
					if recorder.Code != http.StatusOK {
						t.Errorf("%s: %d %s", route, recorder.Code, recorder.Body)
					}
				}

				synchronize := service.runtimeAuthSyncHook()
				switched, synchronized := make(chan struct{}), make(chan struct{})
				var edited atomic.Bool
				handler.SetPostAuthPersistHook(func(ctx context.Context, auth *coreauth.Auth) error {
					if !edited.CompareAndSwap(false, true) {
						return synchronize(ctx, auth)
					}
					store.pauseNext.Store(true)
					go func() {
						defer close(switched)
						patch(statusRoute, fmt.Sprintf(`"disabled":%t`, off))
					}()
					closesSoon(t, "the switch reaches its save", store.saving)
					var err error
					go func() {
						defer close(synchronized)
						err = synchronize(ctx, auth)
					}()
					waitForGoroutineInStack(t, "updateCoreAuthForModelRegistration", "lockAuthMutationContext")
					store.resume()
					closesSoon(t, "the edit's copy is synchronized", synchronized)
					closesSoon(t, "the switch is answered", switched)
					return err
				})
				patch(fieldsRoute, edit.fields)

				check := func(when string) {
					t.Helper()
					current, ok := manager.GetByID(id)
					if !ok || current.Disabled != off || (current.Status == coreauth.StatusDisabled) != off {
						t.Errorf("%s, in memory: switched off %t, status %s, want %t", when, current.Disabled, current.Status, off)
					}
					content, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					file := ojson.ParseBytes(content)
					if file.Get("disabled").Bool() != off {
						t.Errorf("%s, in the file: want switched off %t: %s", when, off, content)
					}
					for field, want := range edit.want {
						if got := file.Get(field).String(); got != want {
							t.Errorf("%s, %s in the file: %q, want %q", when, field, got, want)
						}
						if got := fmt.Sprint(current.Metadata[field]); got != want {
							t.Errorf("%s, %s in memory: %q, want %q", when, field, got, want)
						}
					}
					if served := len(models.GetModelsForClient(id)) > 0; served == off {
						t.Errorf("%s: offers models %t, switched off %t", when, served, off)
					}
				}
				check("after both answers")
				patch(fieldsRoute, `"websockets":true`)
				check("after the next save")
			})
		}
	}
}
