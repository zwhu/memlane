package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

const (
	WizardStageSelectAgent      = "select_agent"
	WizardStagePrepareEnv       = "prepare_env"
	WizardStageConnectAndEnable = "connect_and_enable"
)

type FirstWizardState struct {
	Step  int    `json:"step"`
	Stage string `json:"stage"`
}

type clientInitializationReceipt struct {
	Schema    int    `json:"schema_version"`
	Completed string `json:"initialization_completed_at"`
	Date      string `json:"first_used_date"`
	Zone      string `json:"first_used_timezone"`
}

type appState struct {
	clientInitializationReceipt
	FirstWizardState
	StoreID        string `json:"store_id"`
	GuideSince     string `json:"first_memory_since,omitempty"`
	GuideDismissed bool   `json:"first_memory_dismissed,omitempty"`
	Deferred       bool   `json:"deferred,omitempty"`
	CoachMarksDone bool   `json:"coach_marks_done,omitempty"`
	StarterHidden  bool   `json:"starter_hidden,omitempty"`
}

func (config firstRuntimeConfig) appStatePath() string {
	return filepath.Join(config.Root, "app-state.json")
}

func (config firstRuntimeConfig) readAppState() (appState, error) {
	state, found, err := readOptionalJSON[appState](config.appStatePath())
	if err == nil && !found {
		return config.readLegacySetupProgress()
	}
	if found && (state.Schema != 1 || state.StoreID != config.First.StoreID ||
		state.Step < 0 || state.Step > 3 || (state.Stage != "" && !validWizardStage(state.Stage))) {
		err = errors.New("首次配置状态无效或归属不同，保留原文件")
	}
	return state, err
}

func (config firstRuntimeConfig) readLegacySetupProgress() (appState, error) {
	type legacyProgress struct {
		appState
		Schema int `json:"schema"`
	}
	var state appState
	for _, name := range []string{"first-install-wizard.json", "first-install-deferred.json"} {
		old, found, err := readOptionalJSON[legacyProgress](filepath.Join(config.Root, name))
		if err != nil {
			return state, err
		}
		if !found {
			continue
		}
		if old.Schema != 1 || old.StoreID != config.First.StoreID {
			return state, errors.New("首次配置状态无效或归属不同，保留原文件")
		}
		if name == "first-install-deferred.json" {
			state.Deferred = old.Deferred
		} else {
			state.FirstWizardState = old.FirstWizardState
			state.GuideSince, state.GuideDismissed = old.GuideSince, old.GuideDismissed
			if old.Stage == "" && old.Step == 1 {
				state.FirstWizardState = FirstWizardState{Step: 2, Stage: WizardStagePrepareEnv}
			}
		}
	}
	return state, nil
}

func (config firstRuntimeConfig) updateAppState(change func(*appState) error) error {
	unlock, err := lockDirectory(config.Root, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer unlock()
	state, err := config.readAppState()
	if err != nil {
		return err
	}
	before := state
	if err := change(&state); err != nil {
		return err
	}
	if state == before {
		return nil
	}
	state.Schema, state.StoreID = 1, config.First.StoreID
	return writeFirstRuntimeJSON(config.appStatePath(), state)
}

func updateAppState(configPath string, change func(*appState) error) error {
	config, err := loadWritableRuntimeConfig(configPath)
	if err != nil {
		return err
	}
	return config.updateAppState(change)
}

func readAppState(configPath string) (appState, error) {
	config, err := loadFirstRuntimeConfig(configPath)
	if err != nil {
		return appState{}, err
	}
	return config.readAppState()
}

func (config firstRuntimeConfig) initializationReceipt() (clientInitializationReceipt, error) {
	state, err := config.readAppState()
	if err != nil || state.Completed != "" {
		return state.clientInitializationReceipt, err
	}
	legacy, _, err := readOptionalJSON[clientInitializationReceipt](filepath.Join(config.Root, "client-state.json"))
	return legacy, err
}

func FirstInitializationComplete(configPath string) (bool, error) {
	cfg, err := loadFirstRuntimeConfig(configPath)
	if err != nil || cfg.First.Setup || cfg.GenerationMode == "unconfigured" {
		return false, err
	}
	if !validGenerationMode(cfg.GenerationMode) || cfg.Model == "" {
		return false, errors.New("首次提炼配置尚未确认")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	state, profiles, _, err := domain.ReadGenerationSnapshot(ctx, filepath.Join(cfg.Root, "memlane.sqlite3"))
	if errors.Is(err, os.ErrNotExist) {
		return cfg.generationFileComplete()
	}
	if err != nil || state.ActiveProfileID == "" {
		return false, err
	}
	for _, profile := range profiles {
		if profile.ProfileID == state.ActiveProfileID && profile.Revision == state.ActiveRevision && !profile.Removed {
			return validInitializationReceipt(cfg.initializationReceipt())
		}
	}
	return false, errors.New("首次实际启用配置与客户端不同")
}

func (cfg firstRuntimeConfig) generationFileComplete() (bool, error) {
	if cfg.GenerationFile != filepath.Join(cfg.Root, "generation.json") {
		return false, nil
	}
	type generationFile struct {
		Schema   int                       `json:"schema_version"`
		Active   *FirstGenerationReference `json:"active"`
		Profiles map[string][]struct {
			Revision int64 `json:"revision"`
			Profile  struct {
				Mode  string `json:"mode"`
				Model string `json:"model"`
			} `json:"profile"`
		} `json:"profiles"`
	}
	file, found, err := readOptionalJSON[generationFile](cfg.GenerationFile)
	if !found {
		return false, err
	}
	if file.Schema != 2 {
		return false, errors.New("首次提炼配置格式不同")
	}
	if file.Active == nil {
		return false, nil
	}
	for _, row := range file.Profiles[file.Active.ID] {
		if row.Revision == file.Active.Revision && row.Profile.Mode == cfg.GenerationMode && row.Profile.Model == cfg.Model {
			return validInitializationReceipt(cfg.initializationReceipt())
		}
	}
	return false, errors.New("首次实际启用配置与客户端不同")
}

func validInitializationReceipt(state clientInitializationReceipt, err error) (bool, error) {
	if err != nil || state == (clientInitializationReceipt{}) {
		return false, err
	}
	if state.Schema != 1 || state.Zone == "" {
		return false, errors.New("初始化回执格式不同，保留原文件")
	}
	if _, err := time.Parse(time.RFC3339Nano, state.Completed); err != nil {
		return false, err
	}
	_, err = time.Parse("2006-01-02", state.Date)
	return err == nil, err
}

func validWizardStage(stage string) bool {
	return stage == WizardStageSelectAgent || stage == WizardStagePrepareEnv || stage == WizardStageConnectAndEnable
}

func ReadFirstWizardState(configPath string) (FirstWizardState, error) {
	state, err := readAppState(configPath)
	if err != nil || state.Stage != "" {
		return state.FirstWizardState, err
	}
	return FirstWizardState{Step: 3, Stage: WizardStageConnectAndEnable}, nil
}

func SaveFirstWizardState(configPath string, step int, stage string) error {
	if step < 1 || step > 3 {
		return errors.New("无效的首次配置步骤")
	}
	if stage == "" {
		stage = [...]string{WizardStageSelectAgent, WizardStagePrepareEnv, WizardStageConnectAndEnable}[step-1]
	}
	if !validWizardStage(stage) {
		return errors.New("无效的首次配置阶段")
	}
	return updateAppState(configPath, func(state *appState) error {
		state.FirstWizardState = FirstWizardState{Step: step, Stage: stage}
		if state.GuideSince == "" {
			state.GuideSince = time.Now().UTC().Format(time.RFC3339Nano)
		}
		return nil
	})
}

func FirstMemoryGuideSince(configPath string) (time.Time, error) {
	state, err := readAppState(configPath)
	if err != nil || state.GuideDismissed || state.GuideSince == "" {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339Nano, state.GuideSince)
}

func DismissFirstMemoryGuide(configPath string, since time.Time) error {
	return updateAppState(configPath, func(state *appState) error {
		if state.GuideSince != since.UTC().Format(time.RFC3339Nano) {
			return errors.New("首装引导已变更，请重新打开")
		}
		state.GuideDismissed = true
		return nil
	})
}

func SaveFirstSetupDeferred(configPath string) error { return setFirstSetupDeferred(configPath, true) }
func ClearFirstSetupDeferred(configPath string) error {
	return setFirstSetupDeferred(configPath, false)
}

func ensureFirstUseDate(state *appState) {
	now := time.Now()
	if state.Date == "" {
		state.Date = now.Format("2006-01-02")
	}
	if state.Zone == "" {
		zone, _ := now.Zone()
		if loc := now.Location().String(); loc != "" && loc != "Local" {
			zone = loc
		}
		if zone == "" {
			zone = "Local"
		}
		state.Zone = zone
	}
}

func setFirstSetupDeferred(configPath string, deferred bool) error {
	return updateAppState(configPath, func(state *appState) error {
		state.Deferred = deferred
		if deferred {
			ensureFirstUseDate(state)
		}
		return nil
	})
}

func FirstSetupDeferred(configPath string) (bool, error) {
	state, err := readAppState(configPath)
	return state.Deferred, err
}

func EnsureFirstMemoryGuideSince(configPath string) (time.Time, error) {
	var since time.Time
	err := updateAppState(configPath, func(state *appState) error {
		ensureFirstUseDate(state)
		if state.GuideSince == "" {
			now := time.Now().UTC()
			state.GuideSince = now.Format(time.RFC3339Nano)
			since = now
			return nil
		}
		parsed, parseErr := time.Parse(time.RFC3339Nano, state.GuideSince)
		if parseErr != nil {
			now := time.Now().UTC()
			state.GuideSince = now.Format(time.RFC3339Nano)
			since = now
			return nil
		}
		since = parsed
		return nil
	})
	return since, err
}

func CoachMarksDone(configPath string) (bool, error) {
	state, err := readAppState(configPath)
	return state.CoachMarksDone, err
}

func SetCoachMarksDone(configPath string, done bool) error {
	return updateAppState(configPath, func(state *appState) error {
		state.CoachMarksDone = done
		return nil
	})
}

func StarterChecklistHidden(configPath string) (bool, error) {
	state, err := readAppState(configPath)
	return state.StarterHidden, err
}

func SetStarterChecklistHidden(configPath string, hidden bool) error {
	return updateAppState(configPath, func(state *appState) error {
		state.StarterHidden = hidden
		return nil
	})
}
