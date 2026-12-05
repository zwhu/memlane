package gateway

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/kit/daemon"
)

var profileID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

var languageTag = regexp.MustCompile(`^[A-Za-z]{2,8}(?:-[A-Za-z0-9]{1,8})*$`)

type generationView struct {
	domain.GenerationProfile
	HasCredential        bool `json:"has_credential"`
	CredentialConfigured bool `json:"credential_configured"`
}

type generationStore interface {
	GetGenerationConfiguration(context.Context) (domain.GenerationState, error)
	ListGenerationProfiles(context.Context) ([]domain.GenerationProfile, error)
	GetGenerationProfile(context.Context, string, int) (domain.GenerationProfile, error)
	SaveGenerationProfile(context.Context, domain.GenerationProfile, string) (domain.GenerationProfile, error)
	GetGenerationOperation(context.Context, string) (json.RawMessage, error)
	ListGenerationValidations(context.Context) ([]domain.GenerationValidation, error)
	GetGenerationValidation(context.Context, string) (domain.GenerationValidation, error)
	RecordGenerationValidationAutoRevision(context.Context, domain.GenerationValidation, bool) (domain.GenerationValidation, error)
	IsGenerationDigestValidated(context.Context, string) (bool, error)
	ListGenerationHandoffs(context.Context) ([]domain.GenerationHandoff, error)
	GetGenerationHandoff(context.Context, string) (domain.GenerationHandoff, error)
	UpsertGenerationHandoff(context.Context, domain.GenerationHandoff) error
	SetActiveGeneration(context.Context, string, int) error
	SetGenerationStartupError(context.Context, string) error
}

func (s *Server) generationStore() generationStore {
	if s.cfg.Unified != nil {
		return s.cfg.Unified
	}
	return s.cfg.Store
}

func (s *Server) generation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if hasPending, err := s.hasPendingGenerationHandoffs(ctx); err == nil && hasPending {
		s.maybeReconcileHandoffs(ctx, false)
	}
	s.generationSnapshot(w, r)
}

func (s *Server) generationSnapshot(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	state, err := s.generationStore().GetGenerationConfiguration(ctx)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	profiles, err := s.generationStore().ListGenerationProfiles(ctx)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	var credentials []string
	out := make([]generationView, 0, len(profiles))
	for _, p := range profiles {
		key, err := s.generationCredential(p)
		has := p.CredentialRef != "" && err == nil && key != ""
		if has {
			credentials = append(credentials, key)
		}
		out = append(out, generationView{p, has, has})
	}
	if key, err := s.secrets.read(s.cfg.BridgeTokenFile); err == nil {
		credentials = append(credentials, key)
	}
	validations, err := s.generationValidations(ctx, credentials)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	processing, agentDefaults, agentBridges, catalogKinds := detectGenerationBridges(s.cfg.DiscoveryOptions, credentials)
	var model any
	outputLanguage := s.cfg.OutputLanguage
	if !languageTag.MatchString(outputLanguage) || containsCredential(outputLanguage, credentials) {
		outputLanguage = ""
	}
	if s.cfg.Models != nil {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		status, err := s.cfg.Models.ModelStatus(ctx)
		if err != nil {
			model = map[string]any{"ok": false, "error": "model_status_unavailable"}
		} else {
			status.Mode = cleanReceipt(status.Mode, credentials...)
			language := status.OutputLanguage
			if !languageTag.MatchString(language) || containsCredential(language, credentials) || daemon.RedactLogLine(language) != language {
				status.OutputLanguage = ""
			}
			status.ModelDigest = safeModelDigest(status.ModelDigest, credentials...)
			if status.OutputLanguage != "" {
				outputLanguage = status.OutputLanguage
			}
			model = status
		}
	}
	startupRaw := state.StartupError
	if startupRaw == "" {
		startupRaw = s.startupModelError()
	}
	startup := sanitizeError(errors.New(startupRaw))
	for _, key := range credentials {
		startup = strings.ReplaceAll(startup, key, "[REDACTED]")
	}
	resp := map[string]any{"state": map[string]any{"active_profile_id": state.ActiveProfileID,
		"active_revision": state.ActiveRevision, "next_profile_id": state.NextProfileID, "next_revision": state.NextRevision,
		"revision": state.Revision, "startup_error": startup}, "profiles": out, "model_status": model, "validations": validations,
		"handoff_available": s.cfg.Models != nil, "output_language": outputLanguage, "detected_processing_clis": processing,
		"agent_defaults": agentDefaults, "agent_bridges": agentBridges, "agent_catalog_kinds": catalogKinds}
	if s.cfg.Unified != nil && strings.HasSuffix(r.URL.Path, "/state") {
		resp["active_profile_id"], resp["active_revision"] = state.ActiveProfileID, state.ActiveRevision
	}
	if pending, ok, err := s.latestPendingHandoff(ctx); err == nil && ok {
		resp["active_handoff"] = publicHandoff(pending)
	}
	writeJSON(w, 200, resp)
}

func checkGenerationRevision(state domain.GenerationState, expected *int) error {
	if expected != nil && state.Revision != *expected {
		return domain.ErrConflict
	}
	return nil
}

func (s *Server) saveProfile(w http.ResponseWriter, r *http.Request) {
	var in struct {
		domain.GenerationProfile
		APIKey           *string                   `json:"api_key"`
		Profile          *domain.GenerationProfile `json:"profile"`
		ExpectedRevision *int                      `json:"expected_revision"`
		OperationID      string                    `json:"operation_id"`
	}
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &in) {
		return
	}
	p := in.GenerationProfile
	if in.Profile != nil {
		p = *in.Profile
	}
	if id := r.PathValue("id"); id != "" {
		p.ProfileID = id
	}
	if p.ProfileID == "" {
		p.ProfileID = rand.Text()
	}
	if !profileID.MatchString(p.ProfileID) {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	p.Revision, p.Digest, p.CreatedAt, p.Removed = 0, "", "", false
	s.generationMu.Lock()
	defer s.generationMu.Unlock()
	if in.ExpectedRevision != nil {
		state, err := s.generationStore().GetGenerationConfiguration(r.Context())
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if err := checkGenerationRevision(state, in.ExpectedRevision); err != nil {
			writeDomainError(w, err)
			return
		}
	}
	if in.Profile != nil && in.APIKey == nil && p.CredentialVersion != "" {
		prior, err := s.generationStore().ListGenerationProfiles(r.Context())
		if err != nil {
			writeDomainError(w, err)
			return
		}
		for _, v := range prior {
			if v.ProfileID == p.ProfileID && !v.Removed && v.CredentialVersion == p.CredentialVersion {
				p.CredentialRef = v.CredentialRef
				break
			}
		}
	}
	if s.cfg.Unified == nil && (p.Mode == "in_session" || p.Mode == "local") {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	var key string
	if in.APIKey != nil {
		key = strings.TrimSpace(*in.APIKey)
		if (p.Mode != "provider" && p.Mode != "in_session") || p.Provider == "ollama" || key == "" || len(key) > 65536 || strings.ContainsAny(key, "\r\n\x00") {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
		if p.CredentialRef == "" {
			p.CredentialRef = p.ProfileID
		}
		if p.CredentialVersion == "" {
			p.CredentialVersion = rand.Text()
		}
	}
	if err := domain.ValidateGenerationProfile(p); err != nil {
		writeDomainError(w, err)
		return
	}
	if key != "" {
		if err := s.saveCredential(p, key); err != nil {
			writeDomainError(w, err)
			return
		}
	} else if p.CredentialRef != "" {
		var err error
		key, err = s.generationCredential(p)
		if err != nil {
			writeDomainError(w, domain.ErrForbidden)
			return
		}
	}
	if in.OperationID != "" && (!profileID.MatchString(in.OperationID) || containsCredential(in.OperationID, []string{key})) {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	p, err := s.generationStore().SaveGenerationProfile(r.Context(), p, in.OperationID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	status := 200
	if r.Method == http.MethodPost {
		status = 201
	}
	view := generationView{p, key != "", key != ""}
	if in.Profile != nil {
		writeJSON(w, status, struct {
			generationView
			Result map[string]any `json:"result"`
		}{view, map[string]any{"id": p.ProfileID, "revision": p.Revision, "digest": p.Digest}})
		return
	}
	writeJSON(w, status, view)
}

func (s *Server) removeProfile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var in struct {
		ExpectedRevision *int   `json:"expected_revision"`
		OperationID      string `json:"operation_id"`
		ProfileRevision  int    `json:"profile_revision"`
	}
	settingsRequest := r.Method == http.MethodPost && r.ContentLength != 0
	if settingsRequest && !decodeJSON(w, r, s.cfg.MaxBodyBytes, &in) {
		return
	}
	s.generationMu.Lock()
	defer s.generationMu.Unlock()
	state, err := s.generationStore().GetGenerationConfiguration(ctx)
	if err == nil {
		err = checkGenerationRevision(state, in.ExpectedRevision)
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if state.ActiveProfileID == id || state.NextProfileID == id {
		writeError(w, 409, "active_profile_cannot_be_removed", "selected generation profile cannot be removed")
		return
	}
	pendingRef, err := s.hasPendingGenerationHandoffsForProfile(ctx, id)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if pendingRef {
		writeError(w, 409, "pending_handoff_profile_cannot_be_removed", "profile referenced by a pending handoff cannot be removed")
		return
	}
	receipt := map[string]any{"id": id, "deleted": true}
	if s.cfg.Unified != nil {
		err = s.cfg.Unified.RemoveGenerationProfile(ctx, id, in.ProfileRevision, in.OperationID, receipt)
	} else {
		err = s.cfg.Store.WithTx(ctx, func(tx *sql.Tx) error {
			if in.ProfileRevision > 0 {
				var latest int
				if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(revision),0) FROM generation_profiles WHERE profile_id=? AND removed=0", id).Scan(&latest); err != nil {
					return err
				}
				if latest != in.ProfileRevision {
					return domain.ErrConflict
				}
			}
			result, err := tx.ExecContext(ctx, "UPDATE registry SET removed=1 WHERE record_kind='model' AND profile_id=?", id)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if count == 0 {
				return domain.ErrNotFound
			}
			return domain.RecordGenerationOperation(ctx, tx, in.OperationID, receipt)
		})
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if settingsRequest {
		writeJSON(w, 200, map[string]any{"result": receipt})
		return
	}
	w.WriteHeader(204)
}

func (s *Server) generationOperation(w http.ResponseWriter, r *http.Request) {
	// Return only fields written by the Go gateway. Imported operation payloads
	// can have backend diagnostics that are not part of this public receipt.
	raw, err := s.generationStore().GetGenerationOperation(r.Context(), r.PathValue("op"))
	if errors.Is(err, domain.ErrNotFound) {
		writeJSON(w, 200, map[string]bool{"recorded": false})
		return
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	var record struct {
		Recorded bool `json:"recorded"`
		Result   struct {
			ID       string         `json:"id,omitempty"`
			Revision int            `json:"revision,omitempty"`
			Digest   string         `json:"digest,omitempty"`
			Deleted  bool           `json:"deleted,omitempty"`
			Next     *generationRef `json:"next,omitempty"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &record); err != nil || !record.Recorded ||
		(!profileID.MatchString(record.Result.ID) && (record.Result.Next == nil || !profileID.MatchString(record.Result.Next.ID) || record.Result.Next.Revision <= 0)) {
		writeJSON(w, 200, map[string]bool{"recorded": false})
		return
	}
	record.Result.Digest = safeModelDigest(record.Result.Digest)
	writeJSON(w, 200, record)
}

type generationRef struct {
	ID       string `json:"id"`
	Revision int    `json:"revision"`
}

type profileSelection struct {
	ProfileID        string         `json:"profile_id"`
	Revision         int            `json:"revision"`
	Profile          *generationRef `json:"profile"`
	OperationID      string         `json:"operation_id"`
	ExpectedRevision *int           `json:"expected_revision"`
}

func (s *Server) selectedProfile(ctx context.Context, in profileSelection) (domain.GenerationProfile, error) {
	if in.Profile != nil {
		in.ProfileID, in.Revision = in.Profile.ID, in.Profile.Revision
	}
	if !profileID.MatchString(in.ProfileID) || in.Revision < 0 {
		return domain.GenerationProfile{}, domain.ErrInvalidArgument
	}
	if in.Revision == 0 {
		var err error
		if s.cfg.Unified != nil {
			in.Revision, err = s.cfg.Unified.LatestGenerationProfileRevision(ctx, in.ProfileID)
		} else {
			err = s.cfg.Store.DB().QueryRowContext(ctx, "SELECT revision FROM generation_profiles WHERE profile_id=? ORDER BY revision DESC LIMIT 1",
				in.ProfileID).Scan(&in.Revision)
		}
		if err != nil {
			return domain.GenerationProfile{}, err
		}
	}
	p, err := s.generationStore().GetGenerationProfile(ctx, in.ProfileID, in.Revision)
	if err == nil && p.Removed {
		return p, domain.ErrForbidden
	}
	return p, err
}
