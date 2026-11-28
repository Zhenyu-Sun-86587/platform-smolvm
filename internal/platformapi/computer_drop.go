package platformapi

import (
	"context"
	"path"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/guestfiles"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/templates"
)

const desktopDropSessionHeader = "X-Desktop-Session"

type desktopFileDrop struct {
	session string
	upload  guestfiles.V2Write
}

func (s *Server) authorizeDesktopFileDrop(ctx context.Context, principal auth.Principal, binding registry.Binding,
	id string) (func(context.Context) error, error) {
	session, err := s.desktopFor(ctx, id, principal)
	if err != nil {
		return nil, err
	}
	if session.MachineID != binding.MachineID || session.Profile != templates.DesktopComputerUse {
		return nil, auth.ErrForbidden
	}
	if session.BindingID != binding.ID || session.Generation != binding.Generation || session.Epoch != binding.ExecutionEpoch {
		return nil, registry.ErrGeneration
	}
	return func(ctx context.Context) error { return s.verifyDesktop(ctx, id, principal) }, nil
}

func (s *Server) checkDesktopDropTarget(ctx context.Context, binding registry.Binding, upload guestfiles.V2Write) error {
	reply, err := s.callDesktopGuest(ctx, binding, "drop-target", struct{}{})
	if err != nil {
		return err
	}
	if reply.Error != nil {
		return desktopGuestError(reply.Error)
	}
	target := reply.Directory
	if target == "" {
		target = reply.Home
	}
	requested := string(upload.Path)
	if !upload.Archive {
		requested = path.Dir(requested)
	}
	if target != requested {
		return &lifecycle.Failure{Code: "DESKTOP_DROP_TARGET_CHANGED", Message: "The current desktop upload directory changed"}
	}
	return nil
}
