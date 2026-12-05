package bootstrap

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"syscall"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/internal/supervisor"
)

type FirstGenerationReference = supervisor.GenerationReference
type FirstActivationRequest struct {
	Schema    int                      `json:"schema"`
	StoreID   string                   `json:"store_id"`
	Operation string                   `json:"operation_id"`
	Reference FirstGenerationReference `json:"reference"`
	Digest    string                   `json:"digest"`
	Revision  int64                    `json:"revision"`
	Status    string                   `json:"status"`
	Phase     string                   `json:"phase,omitempty"`
}

var ErrFirstActivationRejected = errors.New("首次启用在写入前被拒绝，请核对最新提炼配置")

func PendingFirstActivation(string) (*FirstActivationRequest, error) { return nil, nil }

func validGenerationMode(mode string) bool { return mode == "provider" || mode == "agent_bridge" }

func checkActivationGeneration(ctx context.Context, config firstRuntimeConfig, ref FirstGenerationReference, digest string, revision int64) (domain.GenerationProfile, bool, error) {
	state, profiles, validations, err := domain.ReadGenerationSnapshot(ctx, filepath.Join(config.Root, "memlane.sqlite3"))
	var profile domain.GenerationProfile
	if err != nil {
		return profile, false, err
	}
	active := state.ActiveProfileID == ref.ID && int64(state.ActiveRevision) == ref.Revision
	if !active && (state.ActiveProfileID != "" || state.NextProfileID != ref.ID || int64(state.NextRevision) != ref.Revision || int64(state.Revision) != revision) {
		return profile, false, ErrFirstActivationRejected
	}
	for _, row := range profiles {
		if row.ProfileID == ref.ID && int64(row.Revision) == ref.Revision && row.Digest == digest && !row.Removed {
			profile = row
			break
		}
	}
	if !validGenerationMode(profile.Mode) || profile.Model == "" {
		return profile, false, ErrFirstActivationRejected
	}
	if active {
		return profile, true, nil
	}
	latest, passed := -1, false
	for _, v := range validations {
		if v.Status == "queued" || v.Status == "running" {
			return profile, false, ErrFirstActivationRejected
		}
		if v.Digest != digest || v.ProfileID != ref.ID || int64(v.ProfileRevision) != ref.Revision || v.RegisteredRevision < latest {
			continue
		}
		ok := v.Status == "passed" && v.PlainPassed && v.SchemaPassed && v.QualityPassed
		passed = ok && (v.RegisteredRevision > latest || passed)
		latest = v.RegisteredRevision
	}
	if !passed {
		return profile, false, ErrFirstActivationRejected
	}
	return profile, false, nil
}

func ActivateFirstRuntime(ctx context.Context, prepared FirstRuntime, ref FirstGenerationReference, digest string, revision int64) error {
	if ref.ID == "" || ref.Revision < 1 || len(digest) != 64 || revision < 1 {
		return ErrFirstActivationRejected
	}
	ctx, release := TrackStartupContext(ctx)
	defer release()
	if _, err := validateFirstRuntimeLaunch(prepared); err != nil {
		return err
	}
	_, unlock, err := lockFirstRuntimeStore(prepared.StoreRoot)
	if err != nil {
		return err
	}
	defer unlock()
	config, err := validateFirstRuntimeLaunch(prepared)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	profile, active, err := checkActivationGeneration(ctx, config, ref, digest, revision)
	if err != nil {
		return errors.Join(ErrFirstActivationRejected, err)
	}
	if err := startFirstRuntimeDetachedLocked(ctx, prepared, config); err != nil {
		return err
	}
	if !active {
		client := controlplane.NewClient(controlplane.Config{URL: config.Control.URL, ManagementTokenFile: config.Control.TokenFile})
		// The gateway reconciles this same handoff if the original response was lost.
		id := sha256.Sum256(fmt.Appendf(nil, "%s/%d/%s/%d", ref.ID, ref.Revision, digest, revision))
		input := map[string]any{"profile_id": ref.ID, "revision": ref.Revision, "expected_revision": revision, "operation_id": fmt.Sprintf("first-%x", id[:16])}
		var receipt struct {
			Applied bool `json:"active_committed"`
		}
		if err := client.Request(ctx, "POST", "/api/generation/activate", input, &receipt); err != nil {
			if rejected, ok := errors.AsType[*controlplane.ControlError](err); ok && rejected.IsPreMutationRejected() {
				return errors.Join(ErrFirstActivationRejected, err)
			}
			return err
		}
		if !receipt.Applied {
			return errors.New("引擎未确认首次提炼配置")
		}
		if _, active, err := checkActivationGeneration(ctx, config, ref, digest, revision); err != nil || !active {
			return errors.Join(errors.New("SQLite 尚未确认首次提炼配置"), err)
		}
	}
	unlockConfig, err := lockRuntimeConfigDir(prepared.ConfigPath, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer unlockConfig()
	latest, err := loadFirstRuntimeConfig(prepared.ConfigPath)
	if err != nil {
		return err
	}
	if latest.Root != config.Root || latest.First.StoreID != config.First.StoreID {
		return errors.New("首次运行配置在切换前已变化")
	}
	latest.First.Setup = false
	existing, err := config.initializationReceipt()
	if err != nil {
		return err
	}
	if err := updateRuntimeJSON(prepared.ConfigPath, map[string]any{
		"first_install": latest.First, "generation_mode": profile.Mode,
		"model": profile.Model, "client_state_file": config.appStatePath(),
	}); err != nil {
		return err
	}
	return config.updateAppState(func(state *appState) error {
		if state.Completed != "" {
			_, err := validInitializationReceipt(state.clientInitializationReceipt, nil)
			return err
		}
		if complete, _ := validInitializationReceipt(existing, nil); complete {
			state.clientInitializationReceipt = existing
		} else {
			now := time.Now()
			state.clientInitializationReceipt = clientInitializationReceipt{Schema: 1, Completed: now.Format(time.RFC3339Nano), Date: now.Format("2006-01-02"), Zone: now.Location().String()}
		}
		return nil
	})
}
