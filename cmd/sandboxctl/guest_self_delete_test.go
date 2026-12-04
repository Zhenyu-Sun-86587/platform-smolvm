package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type selfDeleteTestTransport func(*http.Request) (*http.Response, error)

func (t selfDeleteTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return t(r) }

func TestGuestSelfDeleteCLIPrintsIntentBeforeWriteAndRecoversOriginal(t *testing.T) {
	const machineID, epoch, idempotencyKey, opID = "m_current", "current-epoch", "original-key", "op_original"
	const accepted = `{"operation_id":"` + opID + `","machine_id":"` + machineID + `","state":"queued","kind":"delete"}`
	for _, outcome := range []string{"accepted", "disconnect", "reply-body-lost"} {
		t.Run(outcome, func(t *testing.T) {
			var stderr, stdout bytes.Buffer
			calls, writes := 0, 0
			credential := "sbg_" + strings.Repeat("A", 43)
			body := func(status int, data string, headers http.Header) (*http.Response, error) {
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data)), Header: headers}, nil
			}
			wire := selfDeleteTestTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				switch r.URL.Path {
				case "/v1/guest/identity":
					if r.Header.Get("Authorization") != "" {
						t.Fatal("identity leaked the management bearer")
					}
					return body(http.StatusOK, `{"machine_id":"`+machineID+`"}`, nil)
				case "/v1/guest/credential":
					var selector guestCredentialSelector
					if err := json.NewDecoder(r.Body).Decode(&selector); err != nil || selector.Action != "machine.delete" || selector.Target != machineID {
						t.Fatalf("credential selector %+v: %v", selector, err)
					}
					return body(http.StatusOK, `{"token":"`+credential+`","expires_at":"`+time.Now().Add(time.Minute).Format(time.RFC3339Nano)+`"}`, nil)
				case "/v1/guest/self-delete":
					writes++
					if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+credential || r.Header.Get("X-Guest-Target-Machine") != "" ||
						r.Header.Get("If-Control-Epoch") != epoch || r.Header.Get("Idempotency-Key") != idempotencyKey {
						t.Fatalf("unexpected Guest write %s %+v", r.Method, r.Header)
					}
					raw, err := io.ReadAll(r.Body)
					if err != nil || string(raw) != `{"confirm":"current"}` {
						t.Fatalf("unexpected self-delete body %s: %v", raw, err)
					}
					var intent map[string]string
					if err := json.Unmarshal(stderr.Bytes(), &intent); err != nil || intent["machine_id"] != machineID ||
						intent["control_epoch"] != epoch || intent["idempotency_key"] != idempotencyKey {
						t.Fatalf("original management coordinates unavailable before transmission: %s (%v)", &stderr, err)
					}
					headers := http.Header{"Location": {"/v1/operations/" + opID}}
					if outcome == "disconnect" {
						return nil, io.ErrUnexpectedEOF
					}
					if outcome == "reply-body-lost" {
						return body(http.StatusAccepted, `{`, headers)
					}
					return body(http.StatusAccepted, accepted, headers)
				default:
					t.Fatalf("unexpected Guest request %s %s", r.Method, r.URL)
					return nil, io.EOF
				}
			})
			c := &client{jsonOutput: true, epoch: epoch, key: idempotencyKey, token: "must-not-leak",
				base: &url.URL{Scheme: "http", Host: guestRelayAuthority}, http: &http.Client{
					Transport: &guestRelayTransport{wire: wire, cache: make(map[guestCredentialSelector]guestRelayCredential)},
				}}
			cmd := c.guestDeleteSelfCommand()
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetArgs([]string{})
			if err := cmd.Execute(); err == nil || calls != 0 {
				t.Fatalf("unconfirmed command sent traffic, calls=%d error=%v", calls, err)
			}
			cmd.SetArgs([]string{"current", "--yes"})
			err := cmd.Execute()
			if writes != 1 || calls != 3 {
				t.Fatalf("Guest command sent %d calls and %d writes", calls, writes)
			}
			if outcome == "accepted" {
				if err != nil || strings.TrimSpace(stdout.String()) != accepted {
					t.Fatalf("accepted response %s: %v", &stdout, err)
				}
			} else {
				var uncertain *apiError
				if !errors.As(err, &uncertain) || uncertain.Detail.Code != "OUTCOME_UNKNOWN" || uncertain.Detail.Intent == nil {
					t.Fatalf("missing uncertain effect details: %v", err)
				}
				if outcome == "reply-body-lost" && (uncertain.Detail.OperationID != opID || uncertain.Detail.Retry != "poll_operation") {
					t.Fatalf("missing available operation Location: %+v", uncertain.Detail)
				}
			}
		})
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/machines/"+machineID+"/guest-self-delete-operation" ||
			r.Header.Get("Authorization") != "Bearer management-token" || r.Header.Get("If-Control-Epoch") != epoch || r.Header.Get("Idempotency-Key") != idempotencyKey {
			t.Errorf("incorrect management recovery %s %s %+v", r.Method, r.URL.Path, r.Header)
		}
		_, _ = io.WriteString(w, accepted)
	}))
	defer server.Close()
	cmd, _ := rootCommand()
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--json", "--url", server.URL, "--token", "management-token", "--config-dir", t.TempDir(),
		"operations", "guest-self-delete", machineID, "--control-epoch", epoch, "--idempotency-key", idempotencyKey})
	if err := cmd.Execute(); err != nil || strings.TrimSpace(stdout.String()) != accepted {
		t.Fatalf("management recovery response %s: %v", &stdout, err)
	}
}
