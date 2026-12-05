package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"github.com/zwhu/memlane/kit/agents"
)

const connectionOperationLimit = 64
const connectionOperationIDLimit = 128
const connectionOperationByteLimit = 256 << 10

type connectionOperation struct {
	Recorded     bool   `json:"recorded"`
	OperationID  string `json:"operation_id,omitempty"`
	InstanceID   string `json:"instance_id,omitempty"`
	Action       string `json:"action,omitempty"`
	Status       string `json:"status"`
	Outcome      string `json:"outcome,omitempty"`
	Phase        string `json:"phase,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	Revision     int    `json:"revision"`
	Reconcilable bool   `json:"reconcilable,omitempty"`
	BackupPath   string `json:"backup_path,omitempty"`
	Result       any    `json:"result,omitempty"`
}

type storedConnectionOperation struct {
	connectionOperation
	RequestSHA       string          `json:"request_sha,omitempty"`
	HTTPStatus       int             `json:"http_status,omitempty"`
	Reply            json.RawMessage `json:"reply,omitempty"`
	HistoryTruncated bool            `json:"history_truncated,omitempty"`
}

func (s *Server) connectionOperations() ([]storedConnectionOperation, error) {
	raw, err := agents.SafeReadFile(s.connectionOperationsPath(), 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var ops []storedConnectionOperation
	if err == nil {
		err = json.Unmarshal(raw, &ops)
	}
	return ops, err
}

func (s *Server) connectionOperationsPath() string {
	return filepath.Join(filepath.Dir(s.store.Path()), "connection-ops.json")
}

func (s *Server) saveConnectionOperation(op storedConnectionOperation) error {
	ops, err := s.connectionOperations()
	if err != nil {
		return err
	}
	op.HistoryTruncated = len(ops) > 0 && ops[len(ops)-1].HistoryTruncated
	ops = slices.DeleteFunc(ops, func(current storedConnectionOperation) bool { return current.OperationID == op.OperationID })
	ops = append(ops, op)
	ops = ops[max(0, len(ops)-connectionOperationLimit):]
	for {
		raw, err := json.Marshal(ops)
		if err != nil {
			return err
		}
		if len(raw) <= connectionOperationByteLimit {
			return agents.AtomicWriteFile(s.connectionOperationsPath(), raw, 0o600)
		}
		if len(ops) == 1 {
			return errors.New("connection operation exceeds receipt size limit")
		}
		ops = ops[1:]
		ops[len(ops)-1].HistoryTruncated = true
	}
}

func (s *Server) connectionReceipt(id string) (storedConnectionOperation, bool, error) {
	ops, err := s.connectionOperations()
	if err != nil {
		return storedConnectionOperation{}, false, err
	}
	if i := slices.IndexFunc(ops, func(op storedConnectionOperation) bool { return op.OperationID == id }); i >= 0 {
		return ops[i], true, nil
	}
	return storedConnectionOperation{connectionOperation: connectionOperation{
		OperationID: id, Status: "unrecorded", Reconcilable: len(ops) < connectionOperationLimit &&
			(len(ops) == 0 || !ops[len(ops)-1].HistoryTruncated),
	}}, false, nil
}

func connectionConflict(code, phase string) map[string]string {
	return map[string]string{"code": code, "error": code, "phase": phase}
}

func writeConnectionConflict(w http.ResponseWriter, code, phase string) {
	writeJSON(w, http.StatusConflict, connectionConflict(code, phase))
}

func (s *Server) getConnectionOperation(w http.ResponseWriter, r *http.Request) {
	opID := r.PathValue("op")
	if opID == "" || len(opID) > connectionOperationIDLimit {
		writeError(w, http.StatusBadRequest, "invalid_argument", "operation_id must be 1..128 bytes")
		return
	}
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	op, _, err := s.connectionReceipt(opID)
	if writeDomainError(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, op.connectionOperation)
}

func (s *Server) reconcileConnectionOperation(w http.ResponseWriter, r *http.Request) {
	if len(r.PathValue("op")) > connectionOperationIDLimit {
		writeError(w, http.StatusBadRequest, "invalid_argument", "operation_id exceeds 128 bytes")
		return
	}
	var in struct {
		InstanceID string `json:"instance_id"`
		Action     string `json:"action"`
		Revision   *int   `json:"expected_revision"`
		DryRun     bool   `json:"dry_run"`
	}
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &in) {
		return
	}
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	op, found, err := s.connectionReceipt(r.PathValue("op"))
	if writeDomainError(w, err) {
		return
	}
	if found && (in.InstanceID != "" && in.InstanceID != op.InstanceID || in.Action != "" && in.Action != op.Action) {
		writeConnectionConflict(w, "operation_id_conflict", "pre_mutation")
		return
	}
	defaults, err := s.store.GetRegistryDefaults(r.Context())
	if writeDomainError(w, err) {
		return
	}
	op.Revision = defaults.Revision
	complete := op.Status == "complete"
	reply := struct {
		connectionOperation
		AlreadyComplete bool `json:"already_complete,omitempty"`
		Reconciled      bool `json:"reconciled,omitempty"`
	}{connectionOperation: op.connectionOperation, AlreadyComplete: complete}
	switch {
	case in.DryRun:
	case in.Revision == nil || *in.Revision != defaults.Revision:
		writeConnectionConflict(w, "revision_conflict", "pre_mutation")
		return
	case complete:
	case !op.Reconcilable:
		writeConnectionConflict(w, "connection_operation_ambiguous_requires_review", op.Phase)
		return
	default:
		if !found {
			op.InstanceID, op.Action = in.InstanceID, in.Action
		}
		op.Recorded, op.Reconcilable = true, false
		op.Status, op.Outcome, op.Phase, op.ErrorCode = "complete", "rejected", "pre_mutation", "operation_reconciled"
		if writeDomainError(w, s.saveConnectionOperation(op)) {
			return
		}
		reply.connectionOperation, reply.Reconciled = op.connectionOperation, true
	}
	writeJSON(w, http.StatusOK, reply)
}
