package platformapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	platformv1 "sandbox-platform/api/grpc/v1"
)

type publicGRPC struct {
	platformv1.UnimplementedPlatformServiceServer
	api *Server
}

func (s *Server) grpcHandler() http.Handler {
	server := grpc.NewServer()
	platformv1.RegisterPlatformServiceServer(server, &publicGRPC{api: s})
	return server
}

func grpcAuthorization(ctx context.Context) (string, error) {
	values := metadata.ValueFromIncomingContext(ctx, "authorization")
	if len(values) != 1 || !strings.HasPrefix(values[0], "Bearer ") {
		return "", status.Error(codes.Unauthenticated, "a bearer credential is required")
	}
	return values[0], nil
}

// Keep public RPCs on the same registered management routes so validation,
// permissions, idempotency, and platform error codes stay consistent.
func (s *publicGRPC) call(ctx context.Context, method, path string, input any, headers http.Header, out any) error {
	bearer, err := grpcAuthorization(ctx)
	if err != nil {
		return err
	}
	var raw []byte
	if input != nil {
		raw, err = json.Marshal(input)
		if err != nil {
			return status.Error(codes.Internal, "could not encode management request")
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, path, bytes.NewReader(raw))
	if err != nil {
		return status.Error(codes.InvalidArgument, "invalid management request")
	}
	for key, values := range headers {
		req.Header[key] = values
	}
	req.Header.Set("Authorization", bearer)
	for _, organization := range metadata.ValueFromIncomingContext(ctx, strings.ToLower(OrganizationHeader)) {
		req.Header.Add(OrganizationHeader, organization)
	}
	response := grpcRouteResponse{header: make(http.Header)}
	s.api.mux.ServeHTTP(&response, req)
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	if response.code < 200 || response.code >= 300 {
		return grpcRouteError(response.code, response.body.Bytes())
	}
	if err := json.Unmarshal(response.body.Bytes(), out); err != nil {
		return status.Error(codes.Internal, "could not decode management response")
	}
	return nil
}

type grpcRouteResponse struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (w *grpcRouteResponse) Header() http.Header { return w.header }
func (w *grpcRouteResponse) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}
func (w *grpcRouteResponse) Write(data []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(data)
}

func grpcRouteError(httpStatus int, body []byte) error {
	var envelope struct {
		Error struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			RequestID string `json:"request_id"`
			Effect    string `json:"effect"`
			Retry     string `json:"retry"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &envelope)
	detail := envelope.Error
	code := codes.Internal
	switch httpStatus {
	case http.StatusBadRequest:
		code = codes.InvalidArgument
	case http.StatusUnauthorized:
		code = codes.Unauthenticated
	case http.StatusForbidden:
		code = codes.PermissionDenied
	case http.StatusNotFound:
		code = codes.NotFound
	case http.StatusConflict:
		code = codes.FailedPrecondition
		if detail.Code == "REVISION_CONFLICT" || detail.Code == "GENERATION_CONFLICT" || detail.Code == "CONTROL_EPOCH_CHANGED" {
			code = codes.Aborted
		}
	case http.StatusTooManyRequests, http.StatusRequestEntityTooLarge:
		code = codes.ResourceExhausted
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		code = codes.Unavailable
	case http.StatusGatewayTimeout:
		code = codes.DeadlineExceeded
	}
	if detail.Message == "" {
		detail.Message = http.StatusText(httpStatus)
	}
	result := status.New(code, detail.Message)
	if detail.Code != "" {
		withDetail, err := result.WithDetails(&errdetails.ErrorInfo{
			Reason: detail.Code, Domain: "deepfork.platform.v1",
			Metadata: map[string]string{"request_id": detail.RequestID, "effect": detail.Effect, "retry": detail.Retry},
		})
		if err == nil {
			result = withDetail
		}
	}
	return result.Err()
}

func grpcResourceID(id string) (string, error) {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\") {
		return "", status.Error(codes.InvalidArgument, "invalid resource ID")
	}
	return url.PathEscape(id), nil
}

func (s *publicGRPC) GetControl(ctx context.Context, _ *platformv1.GetControlRequest) (*platformv1.GetControlResponse, error) {
	var response struct {
		Epoch string `json:"control_epoch"`
	}
	if err := s.call(ctx, http.MethodGet, "/v1/control", nil, nil, &response); err != nil {
		return nil, err
	}
	return &platformv1.GetControlResponse{ControlEpoch: response.Epoch}, nil
}

func (s *publicGRPC) ListMachines(ctx context.Context, req *platformv1.ListMachinesRequest) (*platformv1.ListMachinesResponse, error) {
	q := url.Values{"cursor": {req.GetCursor()}}
	if limit := req.GetLimit(); limit > 0 {
		q.Set("limit", strconv.FormatUint(uint64(limit), 10))
	}
	var page struct {
		Items []machineView `json:"items"`
		Next  string        `json:"next_cursor"`
	}
	if err := s.call(ctx, http.MethodGet, "/v1/machines?"+q.Encode(), nil, nil, &page); err != nil {
		return nil, err
	}
	result := &platformv1.ListMachinesResponse{NextCursor: page.Next}
	for _, machine := range page.Items {
		result.Machines = append(result.Machines, grpcMachine(machine))
	}
	return result, nil
}

func (s *publicGRPC) GetMachine(ctx context.Context, req *platformv1.GetMachineRequest) (*platformv1.Machine, error) {
	id, err := grpcResourceID(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	var machine machineView
	if err := s.call(ctx, http.MethodGet, "/v1/machines/"+id, nil, nil, &machine); err != nil {
		return nil, err
	}
	return grpcMachine(machine), nil
}

func grpcMachine(m machineView) *platformv1.Machine {
	return &platformv1.Machine{MachineId: m.ID, Name: m.Name, TemplateId: m.TemplateID, Revision: m.Revision,
		BindingGeneration: m.BindingGeneration, PowerState: string(m.PowerState), Ready: m.Ready,
		WebUrl: m.WebURL, DesktopUrl: m.DesktopURL, Labels: m.Labels}
}

func (s *publicGRPC) StartExec(ctx context.Context, req *platformv1.StartExecRequest) (*platformv1.Exec, error) {
	id, err := grpcResourceID(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if req.GetControlEpoch() == "" || req.GetIdempotencyKey() == "" {
		return nil, status.Error(codes.InvalidArgument, "control epoch and idempotency key are required")
	}
	headers := make(http.Header)
	headers.Set("If-Control-Epoch", req.GetControlEpoch())
	headers.Set("Idempotency-Key", req.GetIdempotencyKey())
	if req.MachineRevision != nil {
		headers.Set("If-Match", strconv.Quote(strconv.FormatInt(req.GetMachineRevision(), 10)))
	}
	input := execRequest{Argv: req.GetArgv(), Cwd: req.GetCwd(), User: req.GetUser(),
		Env: req.GetEnv(), Timeout: req.GetTimeoutSeconds()}
	var result execResponse
	if err := s.call(ctx, http.MethodPost, "/v1/machines/"+id+"/execs", input, headers, &result); err != nil {
		return nil, err
	}
	return grpcExec(result, true), nil
}

func (s *publicGRPC) GetExec(ctx context.Context, req *platformv1.GetExecRequest) (*platformv1.Exec, error) {
	id, err := grpcResourceID(req.GetExecId())
	if err != nil {
		return nil, err
	}
	var result execResponse
	if err := s.call(ctx, http.MethodGet, "/v1/execs/"+id, nil, nil, &result); err != nil {
		return nil, err
	}
	return grpcExec(result, false), nil
}

func (s *publicGRPC) StreamExecOutput(req *platformv1.StreamExecOutputRequest, stream grpc.ServerStreamingServer[platformv1.Exec]) error {
	ctx := stream.Context()
	id, err := grpcResourceID(req.GetExecId())
	if err != nil {
		return err
	}
	cursor := req.GetCursor()
	bearer, err := grpcAuthorization(ctx)
	if err != nil {
		return err
	}
	for {
		path := "/v1/execs/" + id + "/output?limit=65536&wait=true&cursor=" + strconv.FormatUint(cursor, 10)
		var result execResponse
		if err := s.call(ctx, http.MethodGet, path, nil, nil, &result); err != nil {
			return err
		}
		if cursor > result.End {
			return status.Error(codes.OutOfRange, "cursor is beyond exec output")
		}
		view := grpcExec(result, true)
		if !view.Done && view.Gap == nil && len(view.Output) == 0 {
			continue
		}
		if _, err := s.api.Auth.Authenticate(ctx, strings.TrimPrefix(bearer, "Bearer ")); err != nil {
			return status.Error(codes.Unauthenticated, "the bearer credential is no longer active")
		}
		if err := stream.Send(view); err != nil || view.Done {
			return err
		}
		cursor = result.Next
	}
}

func grpcExec(result execResponse, includesOutput bool) *platformv1.Exec {
	view := &platformv1.Exec{ExecId: result.ID, MachineId: result.Machine, State: result.State,
		NextCursor: result.Next, EndCursor: result.End, Done: result.Done && (!includesOutput || result.Next >= result.End), Error: result.Error}
	if result.ExitCode != nil {
		exitCode := int32(*result.ExitCode)
		view.ExitCode = &exitCode
	}
	if gap := result.Gap; gap != nil {
		view.Gap = &platformv1.OutputGap{From: gap.From, To: gap.To}
	}
	for _, chunk := range result.Output {
		view.Output = append(view.Output, &platformv1.OutputChunk{Stream: chunk.Stream, Offset: chunk.Offset, Data: chunk.Data})
	}
	return view
}
