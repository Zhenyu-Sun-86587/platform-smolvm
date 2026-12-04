package platformapi

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/guestfiles"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

const fileV2Base = "/v1/machines/{machine}/files/v2"

type fileV2Route struct {
	method, suffix string
	mutation       bool
}

var fileV2Endpoints = []fileV2Route{
	{"GET", "/capabilities", false},
	{"GET", "/list", false},
	{"GET", "/stat", false},
	{"GET", "/exists", false},
	{"GET", "/realpath", false},
	{"GET", "/read", false},
	{"GET", "/archive", false},
	{"PUT", "/write", true},
	{"PUT", "/archive", true},
	{"POST", "/operations", true},
	{"GET", "/transfers/{transfer}", false},
	{"DELETE", "/transfers/{transfer}", false},
}

type fileV2Authority struct {
	principal  auth.Principal
	guestGrant string
	access     func(context.Context) (registry.Binding, func(), error)
	check      func(context.Context) error
	admit      func(context.Context, *sql.Tx) error
}

func (s *Server) fileV2Routes() {
	for _, endpoint := range fileV2Endpoints {
		s.routeMachineToken(endpoint.method+" "+fileV2Base+endpoint.suffix, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			machine := r.PathValue("machine")
			if err := p.Authorize(auth.ActionFiles, machine); err != nil {
				return err
			}
			return s.serveFileV2(w, r, endpoint, fileV2Authority{
				principal: p,
				access: func(ctx context.Context) (registry.Binding, func(), error) {
					return s.Access(ctx, p, machine)
				},
				check: func(ctx context.Context) error { return s.CheckAccessPrincipal(ctx, p, machine) },
			})
		})
	}
}

func (s *Server) serveFileV2(w http.ResponseWriter, r *http.Request, endpoint fileV2Route, access fileV2Authority) error {
	q := r.URL.Query()
	if view := q.Get("view"); view == "saved" || view == "" && (q.Has("view_id") || q.Has("snapshot_id") || q.Has("snapshot_name")) {
		return s.serveSavedFileV2(w, r, endpoint, access)
	} else if q.Has("view_id") || q.Has("snapshot_id") || q.Has("snapshot_name") || view != "" && view != "live" {
		return savedFileUnavailable()
	}
	if endpoint.mutation {
		return s.mutateFileV2(w, r, endpoint, access)
	}
	if endpoint.suffix == "/transfers/{transfer}" {
		return s.observeFileV2(w, r, access)
	}
	if err := access.check(r.Context()); err != nil {
		return err
	}
	binding, release, err := access.access(r.Context())
	if err != nil {
		return err
	}
	defer release()
	if endpoint.suffix == "/capabilities" && access.guestGrant == "" && !nativeFileBinding(binding) {
		return write(w, 200, guestfiles.V2Capabilities{
			Version: 1, Operations: []string{"list", "read", "write"}, MaxUploadBytes: uploadLimit,
		})
	}
	session, err := s.openFileV2(r.Context(), binding, access.check)
	if err != nil {
		return err
	}
	defer session.Close()
	if endpoint.suffix == "/capabilities" {
		capabilities, err := session.CapabilitiesV2()
		if err != nil {
			return err
		}
		return write(w, 200, capabilities)
	}
	return serveFileV2Session(w, r, endpoint.suffix, session)
}

func (s *Server) openFileV2(ctx context.Context, binding registry.Binding, check func(context.Context) error) (*guestfiles.Session, error) {
	if !nativeFileBinding(binding) {
		return nil, &rt.CapabilityError{Capability: guestfiles.CapabilityV2, Status: rt.Capability{
			Status: "unsupported", ReasonCode: "GUEST_FILE_TRANSFER_V2_UNSUPPORTED",
			Message: "This execution does not provide a scoped System Guest Agent.",
		}}
	}
	adapter, err := s.ForBinding(binding)
	if err != nil {
		return nil, err
	}
	return s.openNativeFilesWithAuthority(ctx, binding, adapter, guestfiles.CapabilityV2, check)
}

func fileV2InputPath(text string, raw []byte, allowRoot bool) ([]byte, error) {
	if raw == nil {
		raw = []byte(text)
	} else if text != "" {
		return nil, registry.ErrInvalid
	}
	if err := guestfiles.ValidateV2Path(raw, allowRoot); err != nil {
		return nil, err
	}
	return raw, nil
}

func fileV2QueryPath(q url.Values, fallback string, allowRoot bool) ([]byte, error) {
	text := q.Get("path")
	if q.Has("path_bytes") {
		if q.Has("path") {
			return nil, registry.ErrInvalid
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(q.Get("path_bytes"))
		if err != nil {
			return nil, registry.ErrInvalid
		}
		return fileV2InputPath("", raw, allowRoot)
	}
	if !q.Has("path") {
		text = fallback
	}
	return fileV2InputPath(text, nil, allowRoot)
}

func fileV2Bool(q url.Values, name string) (bool, error) {
	switch q.Get(name) {
	case "true":
		return true, nil
	case "", "false":
		return false, nil
	default:
		return false, registry.ErrInvalid
	}
}

func fileV2Number(value string) (int64, error) {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 {
		return 0, registry.ErrInvalid
	}
	return n, nil
}

type fileV2Reader interface {
	ListV2([]byte, int, []byte) (guestfiles.FilePage, error)
	StatV2([]byte, bool) (guestfiles.FileEntry, error)
	RealpathV2([]byte) (guestfiles.FilePath, error)
	ReadV2([]byte, int64, *int64, bool, io.Writer) (guestfiles.V2Receipt, error)
}

func serveFileV2Session(w http.ResponseWriter, r *http.Request, suffix string, session fileV2Reader) error {
	q := r.URL.Query()
	var fallback string
	if suffix == "/list" {
		fallback = "/"
	}
	target, err := fileV2QueryPath(q, fallback, suffix != "/archive")
	if err != nil {
		return err
	}
	switch suffix {
	case "/list":
		limit := int64(100)
		if q.Has("limit") {
			limit, err = fileV2Number(q.Get("limit"))
			if err != nil || limit == 0 || limit > guestfiles.MaxV2Page {
				return registry.ErrInvalid
			}
		}
		var cursor []byte
		if value := q.Get("cursor"); value != "" {
			cursor, err = base64.StdEncoding.Strict().DecodeString(value)
			if err != nil {
				return registry.ErrInvalid
			}
		}
		page, err := session.ListV2(target, int(limit), cursor)
		if err != nil {
			return err
		}
		return write(w, 200, page)
	case "/stat", "/exists":
		follow, err := fileV2Bool(q, "follow")
		if err != nil {
			return err
		}
		entry, err := session.StatV2(target, follow)
		if suffix == "/exists" && (err == nil || errors.Is(err, rt.ErrNotFound)) {
			return write(w, 200, map[string]bool{"exists": err == nil})
		}
		if err != nil {
			return err
		}
		return write(w, 200, entry)
	case "/realpath":
		result, err := session.RealpathV2(target)
		if err != nil {
			return err
		}
		return write(w, 200, result)
	case "/read", "/archive":
		return downloadFileV2(w, q, target, suffix == "/archive", session)
	default:
		return registry.ErrNotFound
	}
}

func downloadFileV2(w http.ResponseWriter, q url.Values, path []byte, archive bool, session fileV2Reader) error {
	var offset int64
	var length *int64
	if q.Has("offset") {
		var err error
		offset, err = fileV2Number(q.Get("offset"))
		if err != nil {
			return err
		}
	}
	if q.Has("length") {
		n, err := fileV2Number(q.Get("length"))
		if err != nil {
			return err
		}
		length = &n
	}
	contentType := "application/octet-stream"
	if archive {
		contentType = "application/x-tar"
	}
	raw := w.Header()
	raw.Set("Content-Type", contentType)
	raw.Set("Content-Disposition", "attachment")
	raw.Set("Content-Security-Policy", "sandbox")
	raw.Add("Trailer", "X-Content-SHA256")
	body := &fileResponse{w: w}
	receipt, err := session.ReadV2(path, offset, length, archive, body)
	if err != nil {
		if body.started {
			panic(http.ErrAbortHandler)
		}
		raw.Del("Content-Type")
		raw.Del("Content-Disposition")
		raw.Del("Trailer")
		return err
	}
	if !body.started {
		raw.Del("Trailer")
	}
	raw.Set("X-Content-SHA256", receipt.SHA256)
	return nil
}
