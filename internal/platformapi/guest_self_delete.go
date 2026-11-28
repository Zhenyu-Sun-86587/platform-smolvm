package platformapi

import (
	"net/http"

	"sandbox-platform/internal/auth"
)

func (s *Server) guestSelfDeleteReceiptRoutes() {
	s.route("GET /v1/machines/{machine}/guest-self-delete-operation", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := p.Authorize("read", machine); err != nil {
			return err
		}
		op, err := s.DB.GuestSelfDeleteOperation(r.Context(), machine, r.Header.Get("If-Control-Epoch"), r.Header.Get("Idempotency-Key"))
		if err != nil {
			return err
		}
		w.Header().Set("Location", "/v1/operations/"+op.ID)
		return write(w, http.StatusOK, op)
	})
}
