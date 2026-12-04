package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sandbox-platform/internal/auth"
	"strings"
	"testing"

	"sandbox-platform/internal/registry"
)

func TestOrganizationAccountsPermissionsAndReplay(t *testing.T) {
	s, db, owner, ownerToken := newTestAPIServer(t)
	ctx := t.Context()
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	type session struct{ token, cookie, csrf, id string }
	call := func(a session, method, path, org, key, body string, status int) map[string]any {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, s.Config.API.PublicOrigin+"/v1/"+path, strings.NewReader(body))
		if a.token != "" {
			req.Header.Set("Authorization", "Bearer "+a.token)
		}
		req.Header.Set("Origin", s.Config.API.PublicOrigin)
		req.Header.Set("Cookie", a.cookie)
		req.Header.Set("X-CSRF-Token", a.csrf)
		req.Header.Set("If-Control-Epoch", ctl.ControlEpoch)
		req.Header.Set("Idempotency-Key", key)
		if org != "" {
			req.Header.Set(OrganizationHeader, org)
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, rec.Code, status, rec.Body.String())
		}
		var got map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if cookies := rec.Result().Cookies(); len(cookies) == 1 {
			got["fixture_cookie"] = cookies[0].Name + "=" + cookies[0].Value
		}
		return got
	}
	o := session{token: ownerToken, id: owner.ID}
	org1 := call(o, "GET", "organizations", "", "", "", 200)["items"].([]any)[0].(map[string]any)["organization_id"].(string)
	org2 := call(o, "POST", "organizations", "", "create-org", `{"name":"Second"}`, 200)["organization_id"].(string)
	orgPath := func(org, suffix string) string { return "organizations/" + org + suffix }
	invite := func(a session, org, username, role string) map[string]any {
		return call(a, "POST", orgPath(org, "/invitations"), org, "invite-"+username, `{"username":"`+username+`","role":"`+role+`"}`, 200)
	}
	login := func(name string) session {
		out := call(session{}, "POST", "auth/login", "", "", `{"username":"`+name+`","password":"fixture"}`, 200)
		return session{cookie: out["fixture_cookie"].(string), csrf: out["csrf_token"].(string),
			id: out["principal"].(map[string]any)["principal_id"].(string)}
	}
	accept := func(inv map[string]any, status int) {
		call(session{}, "POST", "auth/organization-invitations/accept", "", "",
			`{"token":"`+inv["token"].(string)+`","password":"fixture"}`, status)
	}
	accept(invite(o, org1, "org-admin", "admin"), 200)
	admin := login("org-admin")
	accept(invite(admin, org1, "org-member", "member"), 200)
	accept(invite(o, org2, "org-member", "member"), 200)
	member, secondDevice := login("org-member"), login("org-member")
	accept(invite(o, org2, "org-outsider", "member"), 200)
	outsider := login("org-outsider")
	call(member, "PUT", "organizations/current", "", "", `{"organization_id":"`+org2+`"}`, 200)
	current := func(a session) string {
		return call(a, "GET", "control", "", "", "", 200)["principal"].(map[string]any)["organization_id"].(string)
	}
	if current(member) != org2 || current(secondDevice) != org1 {
		t.Fatal("organization selection leaked to another session")
	}
	call(admin, "GET", orgPath(org2, "/members"), "", "", "", 403)
	call(member, "PATCH", orgPath(org1, ""), org1, "rename-rejected", `{"name":"Denied"}`, 403)
	call(admin, "PATCH", orgPath(org1, ""), org1, "rename", `{"name":"First"}`, 200)

	// Give a common path operation one key in both organizations. Each
	// organization has an independent receipt and independently replays it.
	s.route("POST /v1/fixture/organizations", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		return s.mutate(w, r, p, struct{}{}, func(context.Context, *sql.Tx) (registry.MutationResult, error) {
			body, err := json.Marshal(map[string]string{"organization_id": p.OrganizationID})
			return registry.MutationResult{Response: body}, err
		})
	})
	for _, org := range []string{org1, org2, org1, org2} {
		if got := call(member, "POST", "fixture/organizations", org, "same-key", "{}", 200)["organization_id"]; got != org {
			t.Fatalf("replay for %s returned %v", org, got)
		}
	}
	s.route("POST /v1/fixture/organization-operation", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		return s.accept(w, r, p, struct{}{}, registry.AcceptRequest{Kind: "fixture_processing"})
	})
	first := call(member, "POST", "fixture/organization-operation", org1, "receipt", "{}", 202)["operation_id"].(string)
	second := call(member, "POST", "fixture/organization-operation", org2, "receipt", "{}", 202)["operation_id"].(string)
	if first == second {
		t.Fatal("operation receipt leaked across organizations")
	}
	receipt := "operations/" + first
	call(member, "GET", receipt, org1, "", "", 200)
	call(member, "GET", receipt, org2, "", "", 404)
	call(member, "GET", receipt+"/wait", org2, "", "", 404)
	call(admin, "GET", receipt, org1, "", "", 404)
	call(member, "POST", receipt+"/cancel", org2, "cancel", "{}", 404)
	call(member, "POST", receipt+"/cancel", org1, "cancel", "{}", 200)
	call(member, "GET", receipt+"/wait", org1, "", "", 200)
	if items := call(member, "GET", "operations", org2, "", "", 200)["items"].([]any); len(items) != 1 || items[0].(map[string]any)["operation_id"] != second {
		t.Fatalf("operations for second organization: %+v", items)
	}
	revoked := invite(admin, org1, "revoked", "member")
	call(admin, "DELETE", orgPath(org1, "/invitations/"+revoked["invitation_id"].(string)), org1, "revoke-invite", "", 200)
	accept(revoked, 404)

	team := call(admin, "POST", orgPath(org1, "/teams"), org1, "team", `{"name":"Build"}`, 200)["team_id"].(string)
	otherTeam := call(admin, "POST", orgPath(org1, "/teams"), org1, "other-team", `{"name":"Test"}`, 200)["team_id"].(string)
	teamPath := "/teams/" + team
	call(admin, "PATCH", orgPath(org1, teamPath), org1, "rename-team", `{"name":"Build systems"}`, 200)
	call(admin, "PUT", orgPath(org1, teamPath+"/members/"+member.id), org1, "team-admin", `{"role":"admin"}`, 200)
	call(member, "PUT", orgPath(org1, teamPath+"/members/"+admin.id), org1, "team-member", `{"role":"member"}`, 200)
	call(member, "PUT", orgPath(org1, teamPath+"/members/"+admin.id), org1, "team-member-role", `{"role":"admin"}`, 200)
	call(member, "DELETE", orgPath(org1, teamPath+"/members/"+admin.id), org1, "team-member-remove", "", 200)
	call(member, "PUT", orgPath(org1, teamPath+"/members/"+outsider.id), org1, "outsider-team", `{"role":"member"}`, 403)
	call(member, "PUT", orgPath(org1, "/teams/"+otherTeam+"/members/"+admin.id), org1, "other-team-member", `{"role":"member"}`, 403)
	call(admin, "DELETE", orgPath(org1, "/teams/"+otherTeam), org1, "delete-team", "", 200)

	if err := db.Write(ctx, func(tx *sql.Tx) error {
		for _, item := range []struct{ id, org, owner, visibility string }{
			{"m_private", org1, member.id, "private"}, {"m_shared", org1, o.id, "shared"},
			{"m_other", org2, o.id, "shared"},
		} {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO templates(id,name,version,image_digest,spec_json,capabilities_json)
				VALUES('test-template','Template',1,'fixture','{}','{}')`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
				VALUES(?,?, 'test-template',1,0,'stopped','{}','{}',0)`, item.id, item.id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO machine_ownership VALUES(?,?,?,?)`, item.id, item.org, item.owner, item.visibility); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	get := func(a session, org, machine string, status int) {
		call(a, "GET", "machines/"+machine+"?view=identity", org, "", "", status)
	}
	get(member, org1, "m_private", 200)
	get(admin, org1, "m_private", 404)
	get(o, org1, "m_private", 404)
	get(o, org1, "m_shared", 200)
	get(admin, org1, "m_shared", 200)
	get(member, org1, "m_shared", 200)
	get(outsider, org2, "m_shared", 404)
	key := call(admin, "POST", orgPath(org1, "/keys"), org1, "issue-org-key", `{"access":"read","label":"Reader"}`, 200)
	keySession := session{token: key["token"].(string)}
	get(keySession, "", "m_shared", 200)
	get(keySession, "", "m_private", 404)
	get(keySession, "", "m_other", 404)
	call(o, "DELETE", orgPath(org1, "/members/"+admin.id), org1, "remove-admin", "", 200)
	get(admin, org1, "m_shared", 403)
	get(keySession, "", "m_shared", 200)
	call(o, "DELETE", orgPath(org1, "/keys/"+key["token_id"].(string)), org1, "revoke-org-key", "", 200)
	get(keySession, "", "m_shared", 401)
	sharePath := "machines/m_shared/visibility"
	call(o, "PATCH", sharePath, org1, "original-share", `{"visibility":"shared"}`, 200)
	call(o, "PATCH", sharePath, org1, "make-private", `{"visibility":"private"}`, 200)
	// Replaying the already applied share must not run profile cleanup again
	// or make the private machine visible. This fixture has no execution.
	call(o, "PATCH", sharePath, org1, "original-share", `{"visibility":"shared"}`, 200)
	get(member, org1, "m_shared", 404)
}
