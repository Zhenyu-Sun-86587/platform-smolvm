package platformapi

import (
	"crypto/rand"
	"fmt"
	"net/http"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/machinename"
)

func (s *Server) suggestMachineName(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize("manage", ""); err != nil {
		return err
	}
	seed := [32]byte{}
	if _, err := rand.Read(seed[:]); err != nil {
		return err
	}
	previous := r.URL.Query().Get("previous")
	for offset := 0; ; offset++ {
		name := machinename.Pair(seed, offset)
		if offset >= machinename.Count {
			name = fmt.Sprintf("%s-%d", machinename.Pair(seed, 0), offset-machinename.Count+2)
		}
		if name == previous {
			continue
		}
		var used bool
		if err := s.DB.ReadDB().QueryRowContext(r.Context(),
			"SELECT EXISTS(SELECT 1 FROM machines WHERE name=?)", name).Scan(&used); err != nil {
			return err
		}
		if !used {
			return write(w, http.StatusOK, map[string]string{"name": name})
		}
	}
}
