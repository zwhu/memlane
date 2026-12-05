package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/internal/controlplane"
)

type activationGeneration struct {
	Schema      int                                          `json:"schema_version"`
	Revision    int64                                        `json:"revision"`
	Active      *FirstGenerationReference                    `json:"active"`
	Next        *FirstGenerationReference                    `json:"next"`
	Profiles    map[string][]controlplane.GenerationRow      `json:"profiles"`
	Validations map[string]controlplane.GenerationValidation `json:"validations"`
	sqlite      bool
}

func readActivationGeneration(ctx context.Context, config firstRuntimeConfig) (activationGeneration, error) {
	var state activationGeneration
	current, profiles, validations, err := domain.ReadGenerationSnapshot(ctx, filepath.Join(config.Root, "memlane.sqlite3"))
	if errors.Is(err, os.ErrNotExist) {
		return readJSON[activationGeneration](config.GenerationFile)
	}
	if err != nil {
		return state, err
	}
	state.sqlite = true
	state.Schema, state.Revision = current.SchemaVersion, int64(current.Revision)
	state.Active = generationReference(current.ActiveProfileID, current.ActiveRevision)
	state.Next = generationReference(current.NextProfileID, current.NextRevision)
	state.Profiles = make(map[string][]controlplane.GenerationRow)
	for _, profile := range profiles {
		if !profile.Removed {
			state.Profiles[profile.ProfileID] = append(state.Profiles[profile.ProfileID], controlplane.GenerationRow{
				Revision: int64(profile.Revision), Digest: profile.Digest, Profile: controlplane.GenerationProfile{Mode: profile.Mode, Model: profile.Model},
			})
		}
	}
	state.Validations = make(map[string]controlplane.GenerationValidation)
	for _, v := range validations {
		state.Validations[v.OperationID] = controlplane.GenerationValidation{
			Digest: v.Digest, RegisteredRevision: int64(v.RegisteredRevision), Status: v.Status, Plain: v.PlainPassed,
			Schema: v.SchemaPassed, Quality: v.QualityPassed,
			Reference: &controlplane.GenerationRef{ID: v.ProfileID, Revision: int64(v.ProfileRevision)},
		}
	}
	return state, nil
}

func generationReference(id string, revision int) *FirstGenerationReference {
	if id == "" || revision <= 0 {
		return nil
	}
	return &FirstGenerationReference{ID: id, Revision: int64(revision)}
}

func (state activationGeneration) supportedSchema() bool {
	return state.Schema == 2 || state.sqlite && state.Schema == 1
}

func validGenerationMode(mode string) bool {
	return mode == "provider" || mode == "agent_bridge"
}

func checkActivationGeneration(ctx context.Context, config firstRuntimeConfig, request FirstActivationRequest) (activationGeneration, error) {
	state, err := readActivationGeneration(ctx, config)
	if err != nil {
		return state, err
	}
	mismatch := errors.New("首次启用的提炼选择或验证已变化")
	applied := request.Status == "starting" && state.Active != nil && *state.Active == request.Reference
	if !state.supportedSchema() || (!applied && (state.Active != nil || state.Next == nil || *state.Next != request.Reference || state.Revision != request.Revision)) {
		return state, mismatch
	}
	found := false
	for _, row := range state.Profiles[request.Reference.ID] {
		if row.Revision == request.Reference.Revision && row.Digest == request.Digest &&
			validGenerationMode(row.Profile.Mode) && row.Profile.Model != "" {
			found = true
			break
		}
	}
	var revision int64 = -1
	passed := false
	for _, v := range state.Validations {
		if v.Status == "queued" || v.Status == "running" {
			return state, mismatch
		}
		if v.Digest != request.Digest || v.RegisteredRevision < revision ||
			(state.sqlite && (v.Reference == nil || FirstGenerationReference(*v.Reference) != request.Reference)) {
			continue
		}
		ok := v.Status == "passed" && v.Plain && v.Schema && v.Quality
		if v.RegisteredRevision > revision {
			revision, passed = v.RegisteredRevision, ok
		} else {
			passed = passed && ok
		}
	}
	if !found || !passed {
		return state, mismatch
	}
	return state, nil
}

func applyFirstGeneration(ctx context.Context, configPath string, config firstRuntimeConfig, request FirstActivationRequest, state activationGeneration) error {
	client := controlplane.NewClient(controlplane.Config{URL: config.Control.URL, ManagementTokenFile: config.Control.TokenFile})
	var current struct {
		State struct {
			ID       string `json:"active_profile_id"`
			Revision int64  `json:"active_revision"`
		} `json:"state"`
		Profiles []struct {
			Revision  int64  `json:"revision"`
			ProfileID string `json:"profile_id"`
			Digest    string `json:"digest"`
			Removed   bool   `json:"removed"`
		} `json:"profiles"`
	}
	if err := client.Request(ctx, "GET", "/api/generation", nil, &current); err != nil {
		return err
	}
	profileFound := false
	for _, profile := range current.Profiles {
		if profile.ProfileID == request.Reference.ID && profile.Revision == request.Reference.Revision && profile.Digest == request.Digest && !profile.Removed {
			profileFound = true
			break
		}
	}
	if !profileFound || (current.State.ID != "" && (current.State.ID != request.Reference.ID || current.State.Revision != request.Reference.Revision)) {
		return errors.New("管理服务的提炼配置与已批准版本不同")
	}
	if current.State.ID == "" {
		var receipt struct {
			Applied bool `json:"active_committed"`
		}
		selection := map[string]any{"profile_id": request.Reference.ID, "revision": request.Reference.Revision}
		if state.sqlite {
			selection["expected_revision"], selection["operation_id"] = state.Revision, request.Operation
		}
		if err := client.Request(ctx, "POST", "/api/generation/activate", selection, &receipt); err != nil {
			return err
		}
		if !receipt.Applied {
			return errors.New("引擎未确认首次提炼配置")
		}
	}

	for _, row := range state.Profiles[request.Reference.ID] {
		if row.Revision == request.Reference.Revision {
			if err := updateActivationJSON(configPath, map[string]any{"generation_mode": row.Profile.Mode, "model": row.Profile.Model}); err != nil {
				return err
			}
			break
		}
	}
	now := time.Now()
	clientPath := filepath.Join(config.Root, "client-state.json")
	if err := updateActivationJSON(clientPath, map[string]any{
		"schema_version": 1, "initialization_completed_at": now.Format(time.RFC3339Nano),
		"first_used_date": now.Format("2006-01-02"), "first_used_timezone": now.Location().String(),
	}); err != nil {
		return err
	}
	if state.sqlite {
		return nil
	}
	return updateActivationJSON(config.GenerationFile, map[string]any{"active": request.Reference})
}
