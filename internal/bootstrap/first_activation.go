package bootstrap

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/zwhu/memlane/internal/supervisor"
	"github.com/zwhu/memlane/kit/aiinstaller"
)

const firstActivationFilename = "first-install-activation.json"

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

// ErrFirstActivationRejected identifies a matching receipt rejected before any activation write.
var ErrFirstActivationRejected = errors.New("首次启用在写入前被拒绝，请核对最新提炼配置")

func (r FirstActivationRequest) matches(reference FirstGenerationReference, digest string, revision int64) bool {
	return r.Reference == reference && r.Digest == digest && r.Revision == revision
}

func (r FirstActivationRequest) rejectedBeforeMutation() bool {
	return r.Status == "rejected" && r.Phase == "pre_mutation"
}

func (r FirstActivationRequest) inProgress() bool {
	return r.Status == "approved" || r.Status == "stopping" || r.Status == "starting"
}

func (config firstRuntimeConfig) readActivationRequest(path string) (FirstActivationRequest, error) {
	request, err := readJSON[FirstActivationRequest](path)
	if err != nil {
		return request, err
	}
	if request.Schema != 1 || request.StoreID != config.First.StoreID || request.Operation == "" {
		return request, errors.New("首次启用回执身份不同")
	}
	return request, nil
}

// PendingFirstActivation returns an already approved operation which needs
// completion. The receipt remains authoritative after the setup flag flips.
func PendingFirstActivation(configPath string) (*FirstActivationRequest, error) {
	config, err := loadFirstRuntimeConfig(configPath)
	if err != nil {
		return nil, err
	}
	request, err := config.readActivationRequest(filepath.Join(config.Root, firstActivationFilename))
	switch {
	case errors.Is(err, os.ErrNotExist), err == nil && (request.Status == "completed" || request.rejectedBeforeMutation()):
		return nil, nil
	case err != nil:
		return nil, err
	case request.inProgress():
		return &request, nil
	default:
		return nil, errors.New("首次启用回执需要核对")
	}
}

func ActivateFirstRuntime(ctx context.Context, prepared FirstRuntime, reference FirstGenerationReference, digest string, revision int64) error {
	if reference.ID == "" || reference.Revision < 1 || len(digest) != 64 || revision < 1 {
		return errors.New("请先验证并选择待启用的记忆提炼配置")
	}
	config, err := loadFirstRuntimeConfig(prepared.ConfigPath)
	if err != nil {
		return err
	}
	requestPath := filepath.Join(config.Root, firstActivationFilename)
	var attempted FirstActivationRequest
	installer := aiinstaller.Installer{Root: filepath.Dir(prepared.Resources)}
	err = installer.WithLock(func() error {
		existing, found, err := readOptionalJSON[FirstActivationRequest](requestPath)
		if err != nil {
			return err
		}
		if found {
			attempted = existing
			matching := existing.matches(reference, digest, revision)
			switch {
			case existing.Schema != 1 || existing.StoreID != config.First.StoreID:
				return errors.New("首次启用操作归属不同，保留原回执")
			case existing.Status == "completed", matching && existing.inProgress():
				return nil
			case !existing.rejectedBeforeMutation():
				return errors.New("原启用操作尚待核对，未创建另一项操作")
			case matching:
				_ = os.Remove(requestPath)
				return ErrFirstActivationRejected
			}
		}
		var identifier [16]byte
		if _, err := rand.Read(identifier[:]); err != nil {
			return err
		}
		attempted = FirstActivationRequest{Schema: 1, StoreID: config.First.StoreID, Operation: "first-" + hex.EncodeToString(identifier[:]), Reference: reference, Digest: digest, Revision: revision, Status: "approved"}
		return writePrivateJSON(requestPath, attempted, json.Marshal)
	})
	if err != nil {
		return err
	}
	prepared.ActivationFile = requestPath
	err = StartFirstRuntime(ctx, prepared)
	if err == nil {
		return nil
	}
	receipt, readErr := readJSON[FirstActivationRequest](requestPath)
	if readErr != nil || !receipt.rejectedBeforeMutation() {
		return err
	}
	receipt.Status, receipt.Phase = attempted.Status, attempted.Phase
	if receipt != attempted {
		return err
	}
	_ = installer.WithLock(func() error {
		if current, err := readJSON[FirstActivationRequest](requestPath); err == nil && current.Operation == attempted.Operation && current.rejectedBeforeMutation() {
			_ = os.Remove(requestPath)
		}
		return nil
	})
	return ErrFirstActivationRejected
}

// startFirstRuntimeActivation serializes the handoff until its receipt is durable.
func startFirstRuntimeActivation(ctx context.Context, prepared FirstRuntime, config firstRuntimeConfig, opts firstRuntimeOptions, canonicalStore string) (*FirstRuntimeHandle, error) {
	path := prepared.ActivationFile
	if path != filepath.Join(config.Root, firstActivationFilename) ||
		config.GenerationFile != filepath.Join(config.Root, "generation.json") {
		return nil, errors.New("首次启用回执不属于当前内容库")
	}
	unlock, err := lockRuntimePath(filepath.Join(config.Root, "first-install-activation.lock"),
		os.O_CREATE|os.O_RDWR|syscall.O_NONBLOCK, syscall.LOCK_EX|syscall.LOCK_NB, true)
	if err != nil {
		return nil, err
	}
	defer unlock()

	request, err := config.readActivationRequest(path)
	if err != nil {
		return nil, err
	}
	prepared.ActivationFile = ""
	switch {
	case request.Status == "completed":
		if complete, err := FirstInitializationComplete(prepared.ConfigPath); err != nil || !complete {
			return nil, errors.Join(errors.New("已完成的首次启用缺少有效初始化回执"), err)
		}
		return startFirstRuntimeHandleLocked(ctx, prepared, config, opts, canonicalStore)
	case request.rejectedBeforeMutation():
		return nil, ErrFirstActivationRejected
	case !request.inProgress():
		return nil, errors.New("首次启用回执需要核对")
	}

	check := func() (activationGeneration, error) {
		state, err := checkActivationGeneration(ctx, config, request)
		if err != nil && request.Status != "starting" {
			request.Status, request.Phase = "rejected", "pre_mutation"
			err = errors.Join(ErrFirstActivationRejected, err, writeFirstRuntimeJSON(path, request))
		}
		return state, err
	}
	if _, err := check(); err != nil {
		return nil, err
	}
	owner, err := supervisor.InspectOwnerReadOnly(config.Root)
	if err != nil {
		return nil, err
	}
	if owner.Locked && owner.Record.Phase == "first_install_setup" {
		request.Status = "stopping"
		if err := writeFirstRuntimeJSON(path, request); err != nil {
			return nil, err
		}
		if existing := firstRuntimeHandles.get(canonicalStore); existing != nil && existing.Owned() {
			err = existing.Shutdown(ctx)
		} else {
			err = supervisor.StopVerifiedOwner(ctx, config.Root, prepared.ConfigPath, opts.stopGrace, opts.killWait)
		}
		if err != nil {
			return nil, err
		}
	} else if owner.Locked && (request.Status != "starting" || config.First.Setup) {
		return nil, supervisor.ErrOwnerBusy
	}
	if !owner.Locked || owner.Record.Phase == "first_install_setup" {
		if err := flipFirstRuntimeSetup(config, prepared.ConfigPath, path, &request, check); err != nil {
			return nil, err
		}
	}
	config.First.Setup = false
	handle, err := startFirstRuntimeHandleLocked(ctx, prepared, config, opts, canonicalStore)
	if err != nil {
		return handle, err
	}

	state, err := checkActivationGeneration(ctx, config, request)
	if err != nil {
		return handle, err
	}
	complete, err := FirstInitializationComplete(prepared.ConfigPath)
	if err == nil && !complete {
		if err := applyFirstGeneration(ctx, prepared.ConfigPath, config, request, state); err != nil {
			return handle, err
		}
		complete, err = FirstInitializationComplete(prepared.ConfigPath)
	}
	if err != nil || !complete {
		return handle, errors.Join(errors.New("首次初始化完成回执尚未确认"), err)
	}
	request.Status = "completed"
	return handle, writeFirstRuntimeJSON(path, request)
}

func flipFirstRuntimeSetup(config firstRuntimeConfig, configPath, receiptPath string, request *FirstActivationRequest, check func() (activationGeneration, error)) error {
	lock, err := supervisor.AcquireOwner(config.Root)
	if err != nil {
		return err
	}
	defer lock.Release()
	if _, err := os.Lstat(lock.ReceiptPath()); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(supervisor.ErrRecoveryRequired, err)
	}
	latest, err := loadFirstRuntimeConfig(configPath)
	if err != nil {
		return err
	}
	if latest.Root != config.Root || latest.First.StoreID != request.StoreID || latest.GenerationFile != config.GenerationFile ||
		(!latest.First.Setup && request.Status != "starting") {
		return errors.New("首次运行配置在切换前已变化")
	}
	if _, err := check(); err != nil {
		return err
	}
	unlock, err := lockRuntimeConfigDir(configPath, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer unlock()
	doc, err := readActivationJSON(configPath)
	if err != nil {
		return err
	}
	latest.First.Setup = false
	request.Status = "starting"
	if err := writeFirstRuntimeJSON(receiptPath, request); err != nil {
		return err
	}
	return writeJSONObject(configPath, doc, map[string]any{"first_install": latest.First})
}

func readActivationJSON(path string) (map[string]json.RawMessage, error) {
	doc, err := readJSON[map[string]json.RawMessage](path)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, errors.New("首次启用状态文件必须为 JSON 对象")
	}
	return doc, nil
}

func updateActivationJSON(path string, fields map[string]any) error {
	doc, err := readActivationJSON(path)
	if errors.Is(err, os.ErrNotExist) {
		doc = make(map[string]json.RawMessage)
	} else if err != nil {
		return err
	}
	return writeJSONObject(path, doc, fields)
}

func writeJSONObject(path string, doc map[string]json.RawMessage, fields map[string]any) error {
	for key, value := range fields {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		doc[key] = raw
	}
	return writeFirstRuntimeJSON(path, doc)
}
