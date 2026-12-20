// internal/client/routine.go
// Routines over POST /api/companies/{cid}/routines + GET/PATCH /api/routines/{id}.
//
// server 原始碼實證（2026-07-22）：
//   - 無 DELETE 端點；ROUTINE_STATUSES = active|paused|archived → destroy = PATCH
//     status=archived（archive 即刪除，terminal state）。
//   - updateRoutineSchema = createRoutineSchema.partial() → PATCH 是 partial-merge，
//     provider 只送自己管的欄位（spec §6.3 通則）。
//   - assigneeAgentId nullable → 三態 RawMessage（同 project.leadAgentId 手法）。
//
// 2026-07-29：projectId/goalId/priority/concurrencyPolicy/catchUpPolicy
// 補進來了——重建需要它們。仍不管的欄位：variables/env/folderId/parentIssueId
// （partial PATCH 保留它們）。取捨見 provider 的 routine schema 說明。
package client

import (
	"context"
	"encoding/json"
)

type Routine struct {
	ID              string `json:"id"`
	CompanyID       string `json:"companyId"`
	Title           string `json:"title"`
	Description     string `json:"description,omitempty"`
	Status          string `json:"status,omitempty"`
	AssigneeAgentId string `json:"assigneeAgentId,omitempty"`

	// live 探測（2026-07-29）：實測 routine 掛著 projectId + goalId，priority 與
	// policies 也都有值。這些欄位先前完全不受管，從零重建會全部掉光——
	// 一條巡檢 routine 會變成沒有專案也沒有目標的孤兒。
	// nullable 的兩個用 *string 才分得出「null」與「空字串」。
	ProjectID         *string `json:"projectId"`
	GoalID            *string `json:"goalId"`
	Priority          string  `json:"priority,omitempty"`
	ConcurrencyPolicy string  `json:"concurrencyPolicy,omitempty"`
	CatchUpPolicy     string  `json:"catchUpPolicy,omitempty"`

	// Variables 是 description 裡 {{name}} 樣板的表單 schema。
	// scheduled routine 若 description 用了 {{x}} 卻沒有對應的 required 變數預設值，
	// API 直接 422（"Scheduled routines require defaults for required variables:…"）
	// ⇒ **不管 variables 就等於重建不出任何帶樣板變數的 routine**（實測）。
	Variables []RoutineVariable `json:"variables,omitempty"`

	// ResponsibleUserID：這條 routine 觸發出來的工單、run、子單算在誰名下（PCOPS-93）。
	// 公開觸發（webhook）一律取這個值，呼叫端不能指定（routines.ts:1794-1814）。
	// built-in routine 的值是 "built-in-bundles"（不是真的 user id），所以照原樣讀回、
	// 不做格式驗證。*string：API 可能回 null，要分得出「null」與「空字串」。
	ResponsibleUserID *string `json:"responsibleUserId"`

	// Triggers 只在 GET /api/routines/{id}（detail）出現；trigger resource 的
	// Read 靠它做 list-then-find（trigger 無單獨 GET 端點）。
	Triggers []RoutineTrigger `json:"triggers,omitempty"`
}

// RoutineVariable — openapi：name 必填；type 是
// text|textarea|number|boolean|select|date；defaultValue 是 string|number|boolean
// 的聯集，所以用 RawMessage 承接。**不能用 any + omitempty**：那會把
// `defaultValue: ""`（required=false 的文字變數常見）當成零值丟掉，
// 而 required=false 的變數少了 defaultValue 在 server 端語意不同。
type RoutineVariable struct {
	Name         string          `json:"name"`
	Label        *string         `json:"label,omitempty"`
	Type         string          `json:"type,omitempty"`
	DefaultValue json.RawMessage `json:"defaultValue,omitempty"`
	Required     *bool           `json:"required,omitempty"`
	Options      []string        `json:"options,omitempty"`
}

// RoutineCreateInput 刻意**沒有** responsibleUserId：createRoutineSchema 沒有這個欄位
// （zod 非 strict，送了也會被靜默丟掉），負責人一律是呼叫者本人。要指定別人得先 POST
// 再 PATCH——provider 的 Create 就是這樣做的（PCOPS-93 runner-lab 實測）。
type RoutineCreateInput struct {
	Title             string            `json:"title"`
	Description       string            `json:"description,omitempty"`
	Status            string            `json:"status,omitempty"`
	AssigneeAgentId   string            `json:"assigneeAgentId,omitempty"`
	ProjectID         *string           `json:"projectId,omitempty"`
	GoalID            *string           `json:"goalId,omitempty"`
	Priority          string            `json:"priority,omitempty"`
	ConcurrencyPolicy string            `json:"concurrencyPolicy,omitempty"`
	CatchUpPolicy     string            `json:"catchUpPolicy,omitempty"`
	Variables         []RoutineVariable `json:"variables,omitempty"`
}

// RoutineUpdateInput：指標/RawMessage + omitempty → nil 不進 body（partial-merge 保留）。
//
// ProjectID / GoalID 用 RawMessage 而非 *string：與 AssigneeAgentId 同樣需要三態
// （不送 / 送 JSON null 解除連結 / 送 uuid 字串）。`*string + omitempty` 只有兩態，
// 表達不了「把已連結的 project 解掉」。
type RoutineUpdateInput struct {
	Title             *string         `json:"title,omitempty"`
	Description       *string         `json:"description,omitempty"`
	Status            *string         `json:"status,omitempty"`
	AssigneeAgentId   json.RawMessage `json:"assigneeAgentId,omitempty"`
	ProjectID         json.RawMessage `json:"projectId,omitempty"`
	GoalID            json.RawMessage `json:"goalId,omitempty"`
	Priority          *string         `json:"priority,omitempty"`
	ConcurrencyPolicy *string         `json:"concurrencyPolicy,omitempty"`
	CatchUpPolicy     *string         `json:"catchUpPolicy,omitempty"`
	// RawMessage 而非 []RoutineVariable：需要「不送」與「送空陣列（清空全部變數）」
	// 兩種語意，slice + omitempty 表達不了後者。
	Variables json.RawMessage `json:"variables,omitempty"`
	// ResponsibleUserID 只有兩態（不送／送 user id）：API 的 updateRoutineSchema 是
	// `z.string().trim().min(1).optional()`，不收 null 也不收空字串，所以沒有「清空」。
	// 只有 board（人）能改，且對象必須是該公司的 active 成員，否則 422。
	ResponsibleUserID *string `json:"responsibleUserId,omitempty"`
}

func (c *Client) CreateRoutine(ctx context.Context, companyID string, in RoutineCreateInput) (*Routine, error) {
	var out Routine
	if err := c.do(ctx, "POST", "/api/companies/"+companyID+"/routines", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) GetRoutine(ctx context.Context, id string) (*Routine, error) {
	var out Routine
	if err := c.do(ctx, "GET", "/api/routines/"+id, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) UpdateRoutine(ctx context.Context, id string, in RoutineUpdateInput) (*Routine, error) {
	var out Routine
	if err := c.do(ctx, "PATCH", "/api/routines/"+id, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ArchiveRoutine is the destroy path: body 只帶 status（partial-merge 不動其他欄位）。
func (c *Client) ArchiveRoutine(ctx context.Context, id string) error {
	archived := "archived"
	_, err := c.UpdateRoutine(ctx, id, RoutineUpdateInput{Status: &archived})
	return err
}
