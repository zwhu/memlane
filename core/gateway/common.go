package gateway

import (
	"context"

	"net/http"

	"github.com/zwhu/memlane/core/domain"
)

func validCommonCategory(category string) bool {
	return category == "preference" || category == "experience"
}

func (s *Server) commonList(w http.ResponseWriter, r *http.Request) {
	s.knowledgePage(w, r, "common", "")
}

func (s *Server) commonConfig(ctx context.Context) (domain.CommonConfig, error) {
	c, err := s.store.GetCommonConfig(ctx)
	if err == nil && c.DatasetID == "" {
		err = domain.ErrNotFound
	}
	return c, err
}
