package gateway

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/zwhu/memlane/core/engine"
)

func (s *Server) activityReader() engine.ActivityReader {
	reader, _ := engine.AsActivityReader(s.cfg.Engine)
	return reader
}

func (s *Server) projectCodeActivity(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotImplemented, "unsupported_capability", "静态代码图谱已退役")
}

func (s *Server) ensureProjectCodeDataset(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotImplemented, "unsupported_capability", "静态代码图谱已退役")
}

func (s *Server) triggerProjectCodeIndex(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotImplemented, "unsupported_capability", "静态代码图谱已退役")
}

func resolveAuthorizedRepoPath(requested string, aliases []string) (string, bool) {
	cleanedAliases := make([]string, 0, len(aliases))
	for _, a := range aliases {
		if trimmed := strings.TrimSpace(a); trimmed != "" {
			cleanedAliases = append(cleanedAliases, filepath.Clean(trimmed))
		}
	}
	if len(cleanedAliases) == 0 {
		return "", false
	}
	candidate := cleanedAliases[0]
	if requested != "" {
		cleanReq := filepath.Clean(requested)
		matched := ""
		for _, alias := range cleanedAliases {
			if cleanReq == alias {
				matched = alias
				break
			}
		}
		if matched == "" {
			return "", false
		}
		candidate = matched
	}
	if !filepath.IsAbs(candidate) {
		return "", false
	}
	info, err := os.Lstat(candidate)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", false
	}
	expectedCanonical := canonicalSystemPrefix(candidate)
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil || filepath.Clean(resolved) != expectedCanonical {
		return "", false
	}
	resolvedInfo, err := os.Stat(resolved)
	if err != nil || !resolvedInfo.IsDir() {
		return "", false
	}
	return resolved, true
}

func canonicalSystemPrefix(p string) string {
	clean := filepath.Clean(p)
	for _, prefix := range []string{"/var", "/tmp", "/etc"} {
		if clean == prefix || strings.HasPrefix(clean, prefix+"/") {
			if _, err := os.Stat("/private" + prefix); err == nil {
				return "/private" + clean
			}
		}
	}
	return clean
}

func (s *Server) listPipelineRuns(w http.ResponseWriter, r *http.Request) {
	reader := s.activityReader()
	if reader == nil {
		writeError(w, http.StatusServiceUnavailable, "activity_reader_unavailable", "engine activity reader unavailable")
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	datasetID := strings.TrimSpace(q.Get("dataset_id"))
	limit := parseLimit(q.Get("limit"), 100, 500)
	offset := 0
	if rawOffset := strings.TrimSpace(q.Get("offset")); rawOffset != "" {
		parsed, err := strconv.Atoi(rawOffset)
		if err != nil || parsed < 0 || parsed > 100000 {
			writeError(w, http.StatusBadRequest, "invalid_offset", "offset must be between 0 and 100000")
			return
		}
		offset = parsed
	}

	var allowed []string
	if datasetID != "" {
		if err := s.managedDataset(ctx, datasetID); err != nil {
			writeDomainError(w, err)
			return
		}
	} else {
		var err error
		allowed, err = s.allManagedDatasetIDs(ctx)
		if err != nil {
			writeDomainError(w, err)
			return
		}
	}

	runs, err := reader.ListPipelineRuns(ctx, engine.PipelineRunsQuery{
		DatasetID:         datasetID,
		AllowedDatasetIDs: allowed,
		Limit:             limit,
		Offset:            offset,
	})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if runs == nil {
		runs = []engine.PipelineRun{}
	}
	writeJSON(w, http.StatusOK, runs)
}

func (s *Server) allManagedDatasetIDs(ctx context.Context) ([]string, error) {
	rows, err := readRows(ctx, s.cfg.Store.DB(), `SELECT dataset_id FROM registered_projects WHERE dataset_id<>''
		UNION SELECT dataset_id FROM common_config WHERE dataset_id<>''`, nil, func(row rowScanner) (string, error) {
		var ds string
		err := row.Scan(&ds)
		return ds, err
	})
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return []string{}, nil
	}
	return rows, nil
}
