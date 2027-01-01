package cliproxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher"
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
				router.PATCH("/v8/management/credentials/status", handler.PatchAuthFileStatus)
				switchTo := func(off bool) {
					t.Helper()
					recorder := httptest.NewRecorder()
					router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/status", strings.NewReader(fmt.Sprintf(`{"name":%q,"disabled":%t}`, id, off))))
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

func TestADeletedLoginsModelsStayAwayWhenItsRegistrationIsLate(t *testing.T) {
	for _, addedAgain := range []bool{false, true} {
		t.Run(fmt.Sprintf("added again %t", addedAgain), func(t *testing.T) {
			dir := t.TempDir()
			files := sdkauth.NewFileTokenStore()
			files.SetBaseDir(dir)
			service, manager, _ := newIssue8556Service(t, dir, files)
			path := filepath.Join(dir, "deleted.json")
			old := synthesizeIssue8556Snapshot(t, dir, path, `{"type":"codex","email":"one@example.com","access_token":"made-up"}`)
			id := old.ID
			models := GlobalModelRegistry()
			models.UnregisterClient(id)
			t.Cleanup(func() { models.UnregisterClient(id) })
			offered := func() []string {
				var ids []string
				for _, model := range models.GetModelsForClient(id) {
					ids = append(ids, model.ID)
				}
				slices.Sort(ids)
				return ids
			}
			if _, err := manager.Register(coreauth.WithSkipPersist(context.Background()), old); err != nil {
				t.Fatal(err)
			}
			service.completeModelRegistrationForAuth(context.Background(), old.Clone())
			oldModels := offered()
			if len(oldModels) == 0 {
				t.Fatal("offers no models at the start")
			}

			var deleted atomic.Bool
			var newModels []string
			modelRegistrationTaskHook = func() {
				if !deleted.CompareAndSwap(false, true) {
					return
				}
				service.handleAuthUpdate(context.Background(), watcher.AuthUpdate{Action: watcher.AuthUpdateActionDelete, ID: id})
				if _, ok := manager.GetByID(id); ok || len(offered()) != 0 {
					t.Errorf("deleted, but the login is there %t and offers %v", ok, offered())
				}
				if addedAgain {
					again := synthesizeIssue8556Snapshot(t, dir, path, `{"type":"claude","email":"two@example.com","access_token":"made-up-too"}`)
					service.handleAuthUpdate(context.Background(), watcher.AuthUpdate{Action: watcher.AuthUpdateActionAdd, ID: again.ID, Auth: again})
					newModels = offered()
					if again.ID != id || len(newModels) == 0 || slices.Equal(newModels, oldModels) {
						t.Errorf("added again as %s with %v, was %s with %v", again.ID, newModels, id, oldModels)
					}
				}
			}
			t.Cleanup(func() { modelRegistrationTaskHook = nil })
			edited, _ := manager.GetByID(id)
			service.handleAuthUpdate(context.Background(), watcher.AuthUpdate{Action: watcher.AuthUpdateActionModify, ID: id, Auth: edited})
			if !deleted.Load() {
				t.Fatal("the login wasn't deleted before its registration")
			}

			if now := offered(); !slices.Equal(now, newModels) {
				t.Errorf("offers %v, want %v", now, newModels)
			}
			manager.RegisterExecutor(&syncTestExecutor{})
			if picked, err := manager.SelectAuth(context.Background(), "codex", oldModels[0], cliproxyexecutor.Options{}); err == nil {
				t.Errorf("a call for its old model goes to %s", picked.ID)
			}
			if _, ok := manager.GetByID(id); ok != addedAgain {
				t.Errorf("the login is there %t, want %t", ok, addedAgain)
			}
		})
	}
}
