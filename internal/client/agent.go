package client

import (
	"context"
	"encoding/json"
)

// Agent is the paperclip agent as returned by GET /api/agents/{id}.
//
// live 探測（2026-07-21）：
//   - capabilities 是「字串」不是陣列（CEO=null，engineer 是一段中文說明）。
//   - reportsTo 是 nullable uuid（根 agent 為 null）。
//   - adapterConfig 是 opaque bag：provider 只管 model/engine/chrome/env，其餘 key
//     （paperclipSkillSync、instructions*、graceSec、dangerouslySkipPermissions、未知 key…）
//     由 paperclip 自己維護，Update 時必須原封保留 → 用 map[string]any 承接，靠
//     MergeAdapterConfig 只疊管理的 key。
type Agent struct {
	ID            string         `json:"id"`
	CompanyID     string         `json:"companyId"`
	Name          string         `json:"name"`
	Role          string         `json:"role,omitempty"`
	Title         string         `json:"title,omitempty"`
	Icon          string         `json:"icon,omitempty"`
	Capabilities  string         `json:"capabilities,omitempty"`
	ReportsTo     string         `json:"reportsTo,omitempty"`
	AdapterType   string         `json:"adapterType,omitempty"`
	Status        string         `json:"status,omitempty"`
	AdapterConfig map[string]any `json:"adapterConfig,omitempty"`

	// 重建覆蓋率補強：最後兩個缺口。
	//
	// Permissions —— 實測部署上**逐 agent 不同**（有的兩個旗標都開、有的只開
	// canCreateSkills、有的全關）。先前不受管 ⇒ 重建全部
	// 拿 server 預設，而預設會隨 paperclip 改版而變。只解出我們管的兩個布林；
	// GET 回應裡的 builtInMutationPolicy / authorizationPolicy 等不解也不送，
	// 靠 PATCH /permissions 的 partial 語意保留。
	Permissions *AgentPermissions `json:"permissions,omitempty"`

	// RuntimeConfig —— heartbeat 排程參數（cooldownSec/intervalSec/wakeOnDemand…）
	// 與 modelProfiles。**openapi 對這個欄位是錯的**：它只列了 modelProfiles，
	// 但 實測 PATCH 送整包 heartbeat 回 200 且值有進去。
	// ⚠️ PATCH 是**整包取代**不是 merge——實測送 {heartbeat:…} 之後 modelProfiles
	// 整個消失。所以寫入前必須先 GET 現況、只換掉 heartbeat 那一格。
	RuntimeConfig map[string]any `json:"runtimeConfig,omitempty"`

	// PausedAt —— 暫停狀態的權威來源。**不要用 status**：那是 runtime 值
	// （idle/running/error 都會出現），拿它當宣告式欄位會與執行狀態打架。
	PausedAt *string `json:"pausedAt"`
}

// AgentPermissions 只映射 provider 管的欄位。指標 = 「API 沒回這個 key」，
// 與「回了 false」必須分得開。
type AgentPermissions struct {
	CanCreateAgents *bool `json:"canCreateAgents,omitempty"`
	CanCreateSkills *bool `json:"canCreateSkills,omitempty"`
}

// AgentCreateInput is the POST /api/companies/{cid}/agents body.
// ReportsTo is a pointer so a root agent (nil) omits the field entirely rather
// than sending an empty string. DesiredSkills is accepted at create-time by the
// API (validated against company skills) — but this provider syncs skills via
// SyncAgentSkills after create for a uniform create/update path, so the resource
// leaves it nil; the field stays here to mirror the API surface (see agent_test.go).
type AgentCreateInput struct {
	Name          string         `json:"name"`
	Role          string         `json:"role,omitempty"`
	Title         string         `json:"title,omitempty"`
	Icon          string         `json:"icon,omitempty"`
	Capabilities  string         `json:"capabilities,omitempty"`
	ReportsTo     *string        `json:"reportsTo,omitempty"`
	DesiredSkills []string       `json:"desiredSkills,omitempty"`
	AdapterType   string         `json:"adapterType,omitempty"`
	AdapterConfig map[string]any `json:"adapterConfig,omitempty"`

	// permissions 在 POST 這條路就吃得下（PATCH /api/agents/{id} 反而沒有這個欄位，
	// 要改既有 agent 得走 PATCH /api/agents/{id}/permissions）。重建走的正是 create，
	// 所以一次到位、不必事後補一輪。
	Permissions   *AgentPermissions `json:"permissions,omitempty"`
	RuntimeConfig map[string]any    `json:"runtimeConfig,omitempty"`

	// InstructionsBundle 只有 create 這條路能用（PATCH 上的同名欄位是 no-op，
	// 見 InstructionsBundleInput 的說明）。nil 就整個不送，讓 paperclip 自己
	// 種預設的 AGENTS.md。
	InstructionsBundle *InstructionsBundleInput `json:"instructionsBundle,omitempty"`
}

// AgentUpdateInput 指標 + omitempty：nil 欄位不進 JSON body → API partial-merge 保留
// 未管欄位（spec §6.3）。
//
// ReplaceAdapterConfig 是 *bool（不是 bool）——因為 false 是我們要「明確送出」的值
// （告訴 server 做 shallow-merge 而非整包替換），若用 `bool + omitempty`，false 會被
// omitempty 吃掉、變成「不送」，server 就會退回預設行為。用指標才能區分「沒設」與「設 false」。
//
// ReportsTo 是 json.RawMessage（不是 *string）——因為它需要「三態」：
//   - nil（omitempty 吃掉）→ 不送 → 保留現況
//   - json.RawMessage("null") → 送出 JSON null → agent 回到根（live 實證 2026-07-22）
//   - json.RawMessage(`"<uuid>"`) → 送出字串 → 指定上級
//
// `*string + omitempty` 只能表達「省略」與「值」兩態，無法送出 JSON null，所以無法把
// 已設定的上級清成根。改用 RawMessage 才能明確送 null。
type AgentUpdateInput struct {
	Name                 *string         `json:"name,omitempty"`
	Role                 *string         `json:"role,omitempty"`
	Title                *string         `json:"title,omitempty"`
	Icon                 *string         `json:"icon,omitempty"`
	Capabilities         *string         `json:"capabilities,omitempty"`
	ReportsTo            json.RawMessage `json:"reportsTo,omitempty"`
	AdapterType          *string         `json:"adapterType,omitempty"`
	AdapterConfig        map[string]any  `json:"adapterConfig,omitempty"`
	ReplaceAdapterConfig *bool           `json:"replaceAdapterConfig,omitempty"`
	// 整包取代語意（見 Agent.RuntimeConfig）：呼叫端負責先 GET 再疊。
	RuntimeConfig map[string]any `json:"runtimeConfig,omitempty"`
}

// managedAdapterConfigKeys are the ONLY adapterConfig keys this provider owns.
// MergeAdapterConfig overlays strictly these — never paperclipSkillSync,
// instructions*, or any server-owned/unknown key.
//
// ⚠️ 這份清單與 provider 的 buildManagedAdapterConfig **必須同步**。少列一個 key，
// create 會寫進去、update 卻靜默不寫（Merge 只 overlay 清單上的 key）——一個只在
// 「改了某個 runtime 旗標」時才現形的 bug。2026-07-29 加四個旗標時差點漏掉。
var managedAdapterConfigKeys = []string{
	"model", "engine", "chrome", "env",
	"dangerouslySkipPermissions", "graceSec", "maxTurnsPerRun", "timeoutSec",
}

// MergeAdapterConfig overlays ONLY the provider-managed keys from `managed`
// onto a fresh copy of `current`, preserving every other key that paperclip
// owns (paperclipSkillSync, instructions*, dangerouslySkipPermissions, and any
// unknown future key). It never mutates its inputs.
//
// This is the crux of the resource's Update path: the API's adapterConfig is an
// opaque bag; a naive PATCH that replaced the whole bag would silently wipe the
// skill-sync and instruction pointers paperclip injects. The caller GETs the
// current bag, calls this to overlay just its four keys, then PATCHes the result
// with replaceAdapterConfig=false. Restricting the overlay to the fixed managed
// set (rather than blindly copying every key in `managed`) means a stray key can
// never clobber a server-owned one.
func MergeAdapterConfig(current, managed map[string]any) map[string]any {
	out := make(map[string]any, len(current)+len(managedAdapterConfigKeys))
	for k, v := range current {
		out[k] = v
	}
	for _, k := range managedAdapterConfigKeys {
		if v, ok := managed[k]; ok {
			out[k] = v
		}
	}
	return out
}

func (c *Client) CreateAgent(ctx context.Context, companyID string, in AgentCreateInput) (*Agent, error) {
	var out Agent
	if err := c.do(ctx, "POST", "/api/companies/"+companyID+"/agents", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetAgent reads a single agent. live 探測：GET /api/agents/{id} 可獨立運作（不需 company id），
// 已刪除的 agent 回 404 "Agent not found"（用 IsGone 判定）。
func (c *Client) GetAgent(ctx context.Context, id string) (*Agent, error) {
	var out Agent
	if err := c.do(ctx, "GET", "/api/agents/"+id, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) UpdateAgent(ctx context.Context, id string, in AgentUpdateInput) (*Agent, error) {
	var out Agent
	if err := c.do(ctx, "PATCH", "/api/agents/"+id, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DeleteAgent(ctx context.Context, id string) error {
	return c.do(ctx, "DELETE", "/api/agents/"+id, nil, nil)
}

// UpdateAgentPermissions —— PATCH /api/agents/{id}/permissions。
// 這是**獨立端點**：PATCH /api/agents/{id} 的 body schema 沒有 permissions，
// 送過去只會被忽略。partial 語意，所以沒送的 key（trustPreset、authorizationPolicy、
// builtInMutationPolicy）原樣保留。
func (c *Client) UpdateAgentPermissions(ctx context.Context, id string, in AgentPermissions) error {
	return c.do(ctx, "PATCH", "/api/agents/"+id+"/permissions", in, nil)
}

// PauseAgent / ResumeAgent —— POST /api/agents/{id}/pause｜resume，body 皆為空。
// 暫停不是 PATCH status 能表達的：status 混著 runtime 值（running/error），
// 這兩支才是意圖明確的操作。
func (c *Client) PauseAgent(ctx context.Context, id string) error {
	return c.do(ctx, "POST", "/api/agents/"+id+"/pause", struct{}{}, nil)
}

func (c *Client) ResumeAgent(ctx context.Context, id string) error {
	return c.do(ctx, "POST", "/api/agents/"+id+"/resume", struct{}{}, nil)
}

type agentSkillsSyncInput struct {
	// 一定要初始化成 []string{}（非 nil），否則空清單會序列化成 null 而非 []。
	DesiredSkills []string `json:"desiredSkills"`

	// mode 是**必填**，上游 #10978（feat(skills): require explicit merge modes）加的。
	// route 前面掛了 requireAgentSkillAssignmentMode middleware，body 沒有
	// mode ∈ {add, remove, replace} 就直接 422，連 validate() 都到不了：
	//
	//   Skill sync requires mode: "add", "remove", or "replace".
	//   Use "replace" only to overwrite the complete desired skill set.
	//
	// provider 是宣告式的：tfvars 的 desired_skills 就是完整的期望集合，
	// 拿掉一項必須真的移除 ⇒ 只有 "replace" 是對的語意。"add" 會讓移除變成 no-op，
	// terraform 會陷入「plan 有 diff、apply 沒效果、下次 plan 還有 diff」的迴圈。
	//
	// 對**尚未升級**的 paperclip（本欄位加上時 live 是上游 c54936e2e + 六顆 patch）
	// 這是個被忽略的多餘欄位，不影響行為——所以可以在升級前先送，不必兩邊同步切換。
	Mode string `json:"mode"`
}

// SyncAgentSkills sets an agent's desired skills via POST /api/agents/{id}/skills/sync.
// live 探測：寫入 adapterConfig.paperclipSkillSync.desiredSkills；skill 參照必須存在於 company
// （未知參照回 422）；空清單合法（清空）。
func (c *Client) SyncAgentSkills(ctx context.Context, id string, skills []string) error {
	if skills == nil {
		skills = []string{}
	}
	return c.do(ctx, "POST", "/api/agents/"+id+"/skills/sync",
		agentSkillsSyncInput{DesiredSkills: skills, Mode: "replace"}, nil)
}
