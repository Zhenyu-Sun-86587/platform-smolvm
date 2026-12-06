package platformapi

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

// Don't hand an old ID-based browser origin to a machine with a matching name.
var retiredMachineLabel = regexp.MustCompile(`^vm-[0-9a-f]{32}$`)

func (s *Server) machineWebHost(ctx context.Context, id string) string {
	domain := s.Config.Gateway.AppsDomain
	if domain == "" {
		return ""
	}
	var label string
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT h.label FROM machine_hostnames h JOIN machines m ON m.id=h.machine_id
		WHERE h.machine_id=? AND m.deleted_at IS NULL`, id).Scan(&label)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
			slog.Warn("read machine hostname", "error", err)
		}
		return ""
	}
	return label + "." + domain
}

func requestHostname(authority string) string {
	if host, _, err := net.SplitHostPort(authority); err == nil {
		authority = host
	}
	return strings.ToLower(authority)
}

func (s *Server) webMachine(ctx context.Context, host string) string {
	domain := s.Config.Gateway.AppsDomain
	label, ok := strings.CutSuffix(host, "."+domain)
	if domain == "" || !ok || strings.Contains(label, ".") {
		return ""
	}
	var id string
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT h.machine_id FROM machine_hostnames h JOIN machines m ON m.id=h.machine_id
		WHERE h.label=? AND m.deleted_at IS NULL`, label).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
		slog.Warn("resolve machine hostname", "error", err)
	}
	return id
}

func (s *Server) reconcileMachineHostnames(ctx context.Context) error {
	rows, err := s.DB.ReadDB().QueryContext(ctx, `SELECT m.id,m.name FROM machines m
		WHERE m.deleted_at IS NULL AND NOT EXISTS(SELECT 1 FROM machine_hostnames WHERE machine_id=m.id)
		ORDER BY m.rowid`)
	if err != nil {
		return err
	}
	var pending [][2]string
	for rows.Next() {
		var machine [2]string
		if err := rows.Scan(&machine[0], &machine[1]); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, machine)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, machine := range pending {
		id, name := machine[0], machine[1]
		base := lifecycle.SanitizeGuestHostname(name)
		label := base
		for n := 2; ; n++ {
			if !retiredMachineLabel.MatchString(label) {
				var taken bool
				if err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machine_hostnames WHERE label=?)
					OR EXISTS(SELECT 1 FROM services WHERE public_host=?)`, label, label+"."+s.Config.Gateway.AppsDomain).Scan(&taken); err != nil {
					return err
				}
				if !taken {
					break
				}
			}
			suffix := "-" + strconv.Itoa(n)
			label = strings.TrimRight(base[:min(len(base), 63-len(suffix))], "-") + suffix
		}
		if err := s.DB.Write(ctx, func(tx *sql.Tx) error {
			result, err := tx.ExecContext(ctx, `INSERT INTO machine_hostnames(label,machine_id)
				SELECT ?,id FROM machines WHERE id=? AND name=? COLLATE BINARY AND deleted_at IS NULL ON CONFLICT DO NOTHING`, label, id, name)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n == 0 {
				return err
			}
			return registry.AppendEvent(ctx, tx, "machine", id, "", map[string]string{"action": "machine_hostname_ready"}, false)
		}); err != nil {
			return err
		}
	}
	return nil
}

// A link opened in a browser can use the existing console login to get a
// single-use preview ticket. API clients and request bodies never follow this path.
func (s *Server) machineWebNavigation(w http.ResponseWriter, r *http.Request, mid string) bool {
	if mid == "" || r.Method != http.MethodGet || r.URL.Path != "/" || r.URL.RawQuery != "" ||
		r.Header.Get("Authorization") != "" || r.Header.Get("Sec-Fetch-Mode") != "navigate" ||
		r.Header.Get("Sec-Fetch-Dest") != "document" || !strings.Contains(r.Header.Get("Accept"), "text/html") {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, s.Config.API.PublicOrigin+"/#/machines/"+mid+"/networking?open=web", http.StatusFound)
	return true
}

func (s *Server) httpServiceForHost(ctx context.Context, host string) (service, error) {
	return readService(s.DB.ReadDB().QueryRowContext(ctx, "SELECT "+serviceCols+` FROM services WHERE public_host=? AND kind IN ('http','https') AND enabled=1
		AND EXISTS (SELECT 1 FROM machines WHERE id=services.machine_id AND deleted_at IS NULL)`, host))
}

func (s *Server) httpServiceForMachine(ctx context.Context, id string) (service, error) {
	rows, err := s.DB.ReadDB().QueryContext(ctx, "SELECT "+serviceCols+` FROM services
		WHERE machine_id=? AND enabled=1 AND kind IN ('http','https') AND public_host IS NOT NULL
		AND EXISTS (SELECT 1 FROM machines WHERE id=services.machine_id AND deleted_at IS NULL)
		ORDER BY (name='web') DESC, id LIMIT 2`, id)
	if err != nil {
		return service{}, err
	}
	defer rows.Close()
	var target service
	for rows.Next() {
		candidate, err := readService(rows)
		if err != nil {
			return service{}, err
		}
		if target.ID == "" {
			target = candidate
		} else if target.Name != "web" {
			return service{}, &lifecycle.Failure{Code: "AMBIGUOUS_WEB_SERVICE", Message: "select a service URL or name exactly one HTTP service web"}
		}
	}
	if err := rows.Err(); err != nil {
		return service{}, err
	}
	if target.ID == "" {
		return service{}, sql.ErrNoRows
	}
	return target, nil
}
