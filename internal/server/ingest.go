package server

import (
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/auth"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/ingest"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
)

// Tools and sources ------------------------------------------------------------------------------------------------

func (s *Server) listTools(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.IngestRead); err != nil {
		return err
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		tools, err := ingest.ListTools(r.Context(), tx)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"tools": tools})
		return nil
	})
}

func (s *Server) enableTool(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.IngestWrite); err != nil {
		return err
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		if err := org.EnableTool(r.Context(), tx, p.op(), r.PathValue("id")); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

func (s *Server) setUsageSource(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.IngestWrite); err != nil {
		return err
	}
	var in struct {
		UsageSource string `json:"usage_source"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if in.UsageSource != ingest.FromEvents && in.UsageSource != ingest.FromMetrics {
		return badRequest("usage_source must be events or metrics.")
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		if err := ingest.SetUsageSource(r.Context(), tx, p.op(), r.PathValue("id"), in.UsageSource); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

func (s *Server) listSources(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.IngestRead); err != nil {
		return err
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		sources, err := ingest.ListSources(r.Context(), tx)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"sources": sources})
		return nil
	})
}

// createSource returns the token once. It is not stored and cannot be shown again.
func (s *Server) createSource(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.IngestWrite); err != nil {
		return err
	}
	var in struct {
		ToolID string `json:"tool_id"`
		Name   string `json:"name"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if in.ToolID == "" || in.Name == "" {
		return badRequest("tool_id and name are required.")
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		src, token, err := ingest.CreateSource(r.Context(), tx, p.op(), in.ToolID, in.Name)
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusCreated, map[string]any{"source": src, "token": token})
		return nil
	})
}

func (s *Server) revokeSource(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.IngestWrite); err != nil {
		return err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		if err := ingest.RevokeSource(r.Context(), tx, p.op(), id); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

func (s *Server) listPrices(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.IngestRead); err != nil {
		return err
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		book, err := ingest.LoadPrices(r.Context(), tx)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"version": book.Version, "label": book.Label, "simulated": book.Simulated, "prices": book.Entries()})
		return nil
	})
}

// Identities -------------------------------------------------------------------------------------------------------

func (s *Server) listUnmatched(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.IngestRead); err != nil {
		return err
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		queue, err := ingest.ListUnmatched(r.Context(), tx)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"identities": queue})
		return nil
	})
}

type identityInput struct {
	IdentityKey string `json:"identity_key"`
	MemberID    string `json:"member_id"`
	Status      string `json:"status"`
}

func (s *Server) identityAction(do func(r *http.Request, tx pgx.Tx, p *principal, in identityInput) (any, error)) func(http.ResponseWriter, *http.Request, *principal) error {
	return func(w http.ResponseWriter, r *http.Request, p *principal) error {
		if err := p.require(auth.IngestWrite); err != nil {
			return err
		}
		var in identityInput
		if err := decode(w, r, &in); err != nil {
			return err
		}
		if in.IdentityKey == "" {
			return badRequest("identity_key is required.")
		}
		return s.inOrg(r, p, func(tx pgx.Tx) error {
			out, err := do(r, tx, p, in)
			if err != nil {
				return err
			}
			writeJSON(w, 200, out)
			return nil
		})
	}
}

func (s *Server) mapIdentity() func(http.ResponseWriter, *http.Request, *principal) error {
	return s.identityAction(func(r *http.Request, tx pgx.Tx, p *principal, in identityInput) (any, error) {
		if in.MemberID == "" {
			return nil, badRequest("member_id is required.")
		}
		n, err := ingest.MapIdentity(r.Context(), tx, p.op(), in.IdentityKey, in.MemberID)
		return map[string]int{"records_moved": n}, err
	})
}

func (s *Server) unmapIdentity() func(http.ResponseWriter, *http.Request, *principal) error {
	return s.identityAction(func(r *http.Request, tx pgx.Tx, p *principal, in identityInput) (any, error) {
		n, err := ingest.UnmapIdentity(r.Context(), tx, p.op(), in.IdentityKey)
		return map[string]int{"records_moved": n}, err
	})
}

func (s *Server) identityStatus() func(http.ResponseWriter, *http.Request, *principal) error {
	return s.identityAction(func(r *http.Request, tx pgx.Tx, p *principal, in identityInput) (any, error) {
		if in.Status != "open" && in.Status != "ignored" {
			return nil, badRequest("status must be open or ignored.")
		}
		return map[string]string{"status": in.Status}, ingest.SetIdentityStatus(r.Context(), tx, p.op(), in.IdentityKey, in.Status)
	})
}
