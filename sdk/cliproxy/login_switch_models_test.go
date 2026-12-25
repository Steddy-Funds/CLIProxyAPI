package cliproxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestALoginSwitchedWhileItsStateChangesOffersTheRightModels(t *testing.T) {
	for _, change := range []struct {
		name string
		make func(manager *coreauth.Manager, id, model string) error
	}{
		{"a request started earlier ends", func(manager *coreauth.Manager, id, model string) error {
			manager.MarkResult(context.Background(), coreauth.Result{AuthID: id, Provider: "codex", Model: model, Success: true})
			return nil
		}},
		{"its token is refreshed", func(manager *coreauth.Manager, id, _ string) error {
			manager.RegisterExecutor(&syncTestExecutor{})
			_, err := manager.ForceRefreshAuth(context.Background(), id)
			return err
		}},
	} {
		for _, off := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, switched off %t", change.name, off), func(t *testing.T) {
				t.Setenv("MANAGEMENT_PASSWORD", "")
				dir := t.TempDir()
				files := sdkauth.NewFileTokenStore()
				files.SetBaseDir(dir)
				service, manager, _ := newIssue8556Service(t, dir, files)
				manager.RegisterExecutor(&syncTestExecutor{})

				registered := synthesizeIssue8556Snapshot(t, dir, filepath.Join(dir, "codex-switched.json"), `{"type":"codex","email":"one@example.com","access_token":"made-up","refresh_token":"made-up","disabled":false}`)
				id := registered.ID
				models := GlobalModelRegistry()
				models.UnregisterClient(id)
				t.Cleanup(func() { models.UnregisterClient(id) })
				if _, err := manager.Register(coreauth.WithSkipPersist(context.Background()), registered); err != nil {
					t.Fatal(err)
				}
				service.completeModelRegistrationForAuth(context.Background(), registered.Clone())
				offered := models.GetModelsForClient(id)
				if len(offered) == 0 {
					t.Fatal("offers no models at the start")
				}
				model := offered[0].ID

				handler := management.NewHandlerWithoutConfigFilePath(&internalconfig.Config{AuthDir: dir}, manager)
				handler.SetPostAuthPersistHook(service.runtimeAuthSyncHook())
				router := gin.New()
				router.PATCH("/v0/management/auth-files/status", handler.PatchAuthFileStatus)
				switchTo := func(off bool) {
					t.Helper()
					recorder := httptest.NewRecorder()
					router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPatch, "/v0/management/auth-files/status", strings.NewReader(fmt.Sprintf(`{"name":%q,"disabled":%t}`, id, off))))
					if recorder.Code != http.StatusOK {
						t.Fatalf("switched off %t: %d %s", off, recorder.Code, recorder.Body)
					}
				}
				if !off {
					switchTo(true)
				}

				var changed atomic.Bool
				modelRegistrationTaskHook = func() {
					if !changed.CompareAndSwap(false, true) {
						return
					}
					before, _ := manager.GetByID(id)
					if err := change.make(manager, id, model); err != nil {
						t.Errorf("%s: %v", change.name, err)
					}
					if after, _ := manager.GetByID(id); after.Generation <= before.Generation {
						t.Errorf("%s, but the login's generation is still %d", change.name, after.Generation)
					}
				}
				t.Cleanup(func() { modelRegistrationTaskHook = nil })
				switchTo(off)
				if !changed.Load() {
					t.Fatal("nothing changed between the switch and its models")
				}

				if offers := len(models.GetModelsForClient(id)) > 0; offers == off {
					t.Errorf("offers models %t, switched off %t", offers, off)
				}
				manager.RegisterExecutor(&syncTestExecutor{})
				picked, err := manager.SelectAuth(context.Background(), "codex", model, cliproxyexecutor.Options{})
				if gets := err == nil && picked != nil && picked.ID == id; gets == off {
					t.Errorf("gets calls %t, switched off %t (%v)", gets, off, err)
				}
			})
		}
	}
}
