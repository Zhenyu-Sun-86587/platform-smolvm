package platformapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func (s *Server) machineConsole(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine := r.PathValue("machine")
	if err := p.Authorize(auth.ActionRead, machine); err != nil {
		return err
	}
	query := r.URL.Query()
	after := uint64(0)
	incarnation := query.Get("incarnation")
	follow := query.Get("follow")
	if follow != "" && follow != "true" && follow != "false" || len(incarnation) > 80 {
		return registry.ErrInvalid
	}
	if query.Has("after") {
		offset, err := strconv.ParseUint(query.Get("after"), 10, 53)
		if err != nil || offset != 0 && incarnation == "" {
			return registry.ErrInvalid
		}
		after = offset
	}
	ctx := r.Context()
	read := func() (rt.ConsolePage, error) {
		if err := s.CheckAccessPrincipal(ctx, p, machine); err != nil {
			return rt.ConsolePage{}, err
		}
		return s.readMachineConsole(ctx, machine, incarnation, after)
	}
	page, err := read()
	if err != nil {
		return err
	}
	if follow != "true" {
		return write(w, http.StatusOK, page)
	}

	controller := http.NewResponseController(w)
	w.Header().Set("Content-Type", "application/x-ndjson")
	output := json.NewEncoder(w)
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		if len(page.Data) > 0 || page.Incarnation != incarnation {
			_ = controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := output.Encode(page); err != nil {
				return nil
			}
			if err := controller.Flush(); err != nil {
				return nil
			}
			_ = controller.SetWriteDeadline(time.Time{})
		} else if after == 0 {
			if err := controller.Flush(); err != nil {
				return nil
			}
		}
		incarnation, after = page.Incarnation, page.Next
		if !page.More {
			select {
			case <-ctx.Done():
				return nil
			case <-tick.C:
			}
		}
		page, err = read()
		if err != nil {
			return nil
		}
	}
}

func (s *Server) readMachineConsole(ctx context.Context, machine, incarnation string, after uint64) (rt.ConsolePage, error) {
	m, err := s.DB.GetMachine(ctx, machine)
	if err != nil {
		return rt.ConsolePage{}, err
	}
	if m.DeletedAt != nil {
		return rt.ConsolePage{}, registry.ErrNotFound
	}
	binding := m.CurrentBinding
	if binding == nil && m.ActiveOperationID != "" {
		op, err := s.DB.GetOperation(ctx, m.ActiveOperationID)
		if err != nil {
			return rt.ConsolePage{}, err
		}
		if op.BindingID != "" && op.MachineID == m.ID {
			candidate, err := s.DB.GetBinding(ctx, op.BindingID)
			if err != nil {
				return rt.ConsolePage{}, err
			}
			if candidate.MachineID == m.ID && candidate.Status == "candidate" {
				binding = &candidate
			}
		}
	}
	if binding == nil {
		return rt.ConsolePage{Data: []byte{}}, nil
	}
	adapter, err := s.ForBinding(*binding)
	if err != nil {
		return rt.ConsolePage{}, err
	}
	reader, ok := adapter.(rt.ConsoleReader)
	if !ok {
		return rt.ConsolePage{}, rt.ErrUnsupported
	}
	page, err := reader.ReadConsole(ctx, binding.RuntimeName, incarnation, after)
	if err == nil && (len(page.Data) > 64<<10 || (page.More && len(page.Data) == 0)) {
		return rt.ConsolePage{}, rt.ErrUnavailable
	}
	return page, err
}
