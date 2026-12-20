// internal/provider/routine_responsible_user_test.go
// PCOPS-93：paperclip_routine.responsible_user_id。
//
// 三層測試：
//   - buildRoutineUpdateInput／responsibleUserPatch 的純函式表格測試；
//   - 用 httptest 假 API + resource.UnitTest 跑一遍真的 terraform（不需要 TF_ACC，
//     不碰任何真實實例），驗「先 POST、再 PATCH」的順序、送出的 body、以及
//     「不宣告就沒有 diff」。
//
// 假 API 只模擬這個 resource 會打的三支端點，並刻意照真實 API 的兩條規則：
//   - POST 不收 responsibleUserId，負責人一律是呼叫者（這裡固定是 callerUserID）；
//   - PATCH 的 responsibleUserId 必須是 active 成員，否則 422。
package provider

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/tim80411/terraform-provider-paperclip/internal/client"
)

func TestBuildRoutineUpdateInput_ResponsibleUser(t *testing.T) {
	cases := []struct {
		name        string
		plan, state types.String
		want        *string
	}{
		{"unchanged", types.StringValue("u1"), types.StringValue("u1"), nil},
		{"changed", types.StringValue("u2"), types.StringValue("u1"), strPtr("u2")},
		// unknown 不能送：ValueString() 會攤成 ""，API 回 422。
		{"unknown", types.StringUnknown(), types.StringValue("u1"), nil},
		// null 不能送：API 不收 null（沒有「清空負責人」這回事）。
		{"null", types.StringNull(), types.StringValue("u1"), nil},
		{"first read fills value", types.StringValue("u1"), types.StringNull(), strPtr("u1")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := routineResourceModel{ID: types.StringValue("rt1"), ResponsibleUserID: tc.state}
			plan := state
			plan.ResponsibleUserID = tc.plan

			in := buildRoutineUpdateInput(plan, state)

			if !equalStrPtr(in.ResponsibleUserID, tc.want) {
				t.Errorf("ResponsibleUserID = %v, want %v", deref(in.ResponsibleUserID), deref(tc.want))
			}
		})
	}
}

func TestBuildRoutineUpdateInput_ResponsibleUserOnly_SendsNothingElse(t *testing.T) {
	state := routineResourceModel{
		ID:                types.StringValue("rt1"),
		Title:             types.StringValue("t"),
		Description:       types.StringValue("d"),
		Status:            types.StringValue("active"),
		AssigneeAgentID:   types.StringValue("a1"),
		ResponsibleUserID: types.StringValue("u1"),
	}
	plan := state
	plan.ResponsibleUserID = types.StringValue("u2")

	b, err := json.Marshal(buildRoutineUpdateInput(plan, state))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"responsibleUserId":"u2"}` {
		t.Errorf("PATCH body = %s, want only responsibleUserId", b)
	}
}

func TestResponsibleUserPatch(t *testing.T) {
	caller := "caller"
	cases := []struct {
		name    string
		planned types.String
		created *string
		want    *string
	}{
		{"not declared (unknown)", types.StringUnknown(), &caller, nil},
		{"not declared (null)", types.StringNull(), &caller, nil},
		{"declared = caller → no extra write", types.StringValue("caller"), &caller, nil},
		{"declared other user → patch", types.StringValue("other"), &caller, strPtr("other")},
		{"API returned null → patch", types.StringValue("other"), nil, strPtr("other")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := responsibleUserPatch(tc.planned, &client.Routine{ID: "rt1", ResponsibleUserID: tc.created})
			if ok != (tc.want != nil) || !equalStrPtr(got, tc.want) {
				t.Errorf("responsibleUserPatch = (%v, %v), want %v", deref(got), ok, deref(tc.want))
			}
		})
	}
}

// ── 假 API ─────────────────────────────────────────────────────────────────

const callerUserID = "caller-tim"

type fakeRoutineAPI struct {
	mu       sync.Mutex
	routines map[string]map[string]any
	members  map[string]bool
	calls    []string         // "POST /api/companies/c1/routines" …
	bodies   []map[string]any // 與 calls 對齊的 request body
	nextID   int
}

func newFakeRoutineAPI(members ...string) *fakeRoutineAPI {
	f := &fakeRoutineAPI{routines: map[string]map[string]any{}, members: map[string]bool{callerUserID: true}}
	for _, m := range members {
		f.members[m] = true
	}
	return f
}

func (f *fakeRoutineAPI) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeRoutineAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
		_ = json.Unmarshal(raw, &body)
	}
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	f.bodies = append(f.bodies, body)

	switch {
	case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/api/companies/") && strings.HasSuffix(r.URL.Path, "/routines"):
		f.nextID++
		id := fmt.Sprintf("rt-%d", f.nextID)
		rt := map[string]any{
			"id":                id,
			"companyId":         strings.Split(r.URL.Path, "/")[3],
			"title":             body["title"],
			"description":       "",
			"status":            "active",
			"priority":          "medium",
			"concurrencyPolicy": "coalesce_if_active",
			"catchUpPolicy":     "skip_missed",
			"projectId":         nil,
			"goalId":            nil,
			// 真實 API：createRoutineSchema 沒有這個欄位，負責人一律是呼叫者。
			"responsibleUserId": callerUserID,
		}
		for _, k := range []string{"description", "status", "assigneeAgentId"} {
			if v, ok := body[k]; ok {
				rt[k] = v
			}
		}
		f.routines[id] = rt
		f.writeJSON(w, 201, rt)
	case strings.HasPrefix(r.URL.Path, "/api/routines/"):
		id := strings.TrimPrefix(r.URL.Path, "/api/routines/")
		rt, ok := f.routines[id]
		if !ok {
			f.writeJSON(w, 404, map[string]any{"error": "not found"})
			return
		}
		if r.Method == "PATCH" {
			if u, has := body["responsibleUserId"]; has {
				us, _ := u.(string)
				if !f.members[us] {
					f.writeJSON(w, 422, map[string]any{"error": "Responsible user must be an active company member"})
					return
				}
			}
			for k, v := range body {
				rt[k] = v
			}
		}
		f.writeJSON(w, 200, rt)
	default:
		f.writeJSON(w, 404, map[string]any{"error": "unexpected " + r.Method + " " + r.URL.Path})
	}
}

// patchesWithResponsible 回傳帶 responsibleUserId 的 PATCH body（依序）。
func (f *fakeRoutineAPI) patchesWithResponsible() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for i, c := range f.calls {
		if strings.HasPrefix(c, "PATCH ") {
			if _, ok := f.bodies[i]["responsibleUserId"]; ok {
				out = append(out, f.bodies[i])
			}
		}
	}
	return out
}

func (f *fakeRoutineAPI) postBodies() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for i, c := range f.calls {
		if strings.HasPrefix(c, "POST ") {
			out = append(out, f.bodies[i])
		}
	}
	return out
}

func fakeRoutineConfig(base, responsible string) string {
	line := ""
	if responsible != "" {
		line = fmt.Sprintf("responsible_user_id = %q", responsible)
	}
	return fmt.Sprintf(`
provider "paperclip" {
  api_base = %q
  api_key  = "test-token"
}

resource "paperclip_routine" "r" {
  company_id = "c1"
  title      = "LINE 收單（測試）：{{anchorMessageId}}"
  status     = "paused"
  %s
}
`, base, line)
}

func checkFake(desc string, fn func() error) resource.TestCheckFunc {
	return func(*terraform.State) error {
		if err := fn(); err != nil {
			return fmt.Errorf("%s: %w", desc, err)
		}
		return nil
	}
}

// 主流程：建立時指定別人 → POST 不帶、PATCH 補；之後不宣告也不產生 diff；改人只送這一格。
func TestRoutineResource_responsibleUserID_fakeAPI(t *testing.T) {
	api := newFakeRoutineAPI("user-b", "user-c")
	srv := httptest.NewServer(api)
	defer srv.Close()

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6Factories(),
		Steps: []resource.TestStep{
			{ // 1. 建立時指定 user-b
				Config: fakeRoutineConfig(srv.URL, "user-b"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("paperclip_routine.r", "responsible_user_id", "user-b"),
					checkFake("POST body must not carry responsibleUserId", func() error {
						for _, b := range api.postBodies() {
							if _, has := b["responsibleUserId"]; has {
								return fmt.Errorf("POST body = %v", b)
							}
						}
						return nil
					}),
					checkFake("exactly one PATCH {responsibleUserId: user-b}", func() error {
						p := api.patchesWithResponsible()
						if len(p) != 1 || p[0]["responsibleUserId"] != "user-b" || len(p[0]) != 1 {
							return fmt.Errorf("patches = %v", p)
						}
						return nil
					}),
				),
			},
			{ // 2. 同一份 config → 空 plan
				Config:   fakeRoutineConfig(srv.URL, "user-b"),
				PlanOnly: true,
			},
			{ // 3. 拿掉宣告 → 仍是空 plan（Optional+Computed+UseStateForUnknown）
				Config:   fakeRoutineConfig(srv.URL, ""),
				PlanOnly: true,
			},
			{ // 4. 改成 user-c → PATCH 只送 responsibleUserId
				Config: fakeRoutineConfig(srv.URL, "user-c"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("paperclip_routine.r", "responsible_user_id", "user-c"),
					checkFake("second PATCH carries only responsibleUserId=user-c", func() error {
						p := api.patchesWithResponsible()
						if len(p) != 2 || p[1]["responsibleUserId"] != "user-c" || len(p[1]) != 1 {
							return fmt.Errorf("patches = %v", p)
						}
						return nil
					}),
				),
			},
		},
	})
}

// 指定的就是呼叫者本人 → POST 已經是對的，不該多一次寫入（也就不會多一個修訂版）。
func TestRoutineResource_responsibleUserID_sameAsCaller_noPatch(t *testing.T) {
	api := newFakeRoutineAPI()
	srv := httptest.NewServer(api)
	defer srv.Close()

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6Factories(),
		Steps: []resource.TestStep{
			{
				Config: fakeRoutineConfig(srv.URL, callerUserID),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("paperclip_routine.r", "responsible_user_id", callerUserID),
					checkFake("no responsibleUserId PATCH", func() error {
						if p := api.patchesWithResponsible(); len(p) != 0 {
							return fmt.Errorf("patches = %v", p)
						}
						return nil
					}),
				),
			},
		},
	})
}

// 不宣告 → 讀回 API 的值（呼叫者），不補 PATCH。
func TestRoutineResource_responsibleUserID_undeclared_readsBack(t *testing.T) {
	api := newFakeRoutineAPI()
	srv := httptest.NewServer(api)
	defer srv.Close()

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6Factories(),
		Steps: []resource.TestStep{
			{
				Config: fakeRoutineConfig(srv.URL, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("paperclip_routine.r", "responsible_user_id", callerUserID),
					checkFake("no responsibleUserId PATCH", func() error {
						if p := api.patchesWithResponsible(); len(p) != 0 {
							return fmt.Errorf("patches = %v", p)
						}
						return nil
					}),
				),
			},
			{Config: fakeRoutineConfig(srv.URL, ""), PlanOnly: true},
		},
	})
}

// 對象不是 active 成員 → API 422 → apply 報錯，錯誤訊息說得出 routine 已建立。
func TestRoutineResource_responsibleUserID_nonMember_errors(t *testing.T) {
	api := newFakeRoutineAPI()
	srv := httptest.NewServer(api)
	defer srv.Close()

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6Factories(),
		Steps: []resource.TestStep{
			{
				Config:      fakeRoutineConfig(srv.URL, "not-a-member"),
				ExpectError: regexp.MustCompile(`(?s)Set routine responsible user failed.*was created.*422`),
			},
		},
	})
}

func strPtr(s string) *string { return &s }

func deref(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func equalStrPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
