// internal/provider/routine_resource.go
// paperclip_routine: declarative routine (scheduled agent work definition).
//
// 設計要點（server 原始碼實證，2026-07-22）：
//   - destroy = archive（無 DELETE 端點；archived 是 terminal state）。
//   - Read 時 status=archived 視同已刪（RemoveResource）——UI 手動 archive 會被
//     偵測為漂移並計畫重建。
//   - PATCH partial-merge：只送 schema 管的欄位；v1 不管 priority/policies/
//     variables/env/project 等欄位，它們被 partial PATCH 保留。
//   - trigger 是獨立 resource（paperclip_routine_trigger，TFPC-5 拆分線後補）。
package provider

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/tim80411/terraform-provider-paperclip/internal/client"
)

type routineResource struct {
	client *client.Client
}

func NewRoutineResource() resource.Resource { return &routineResource{} }

type routineResourceModel struct {
	ID                types.String `tfsdk:"id"`
	CompanyID         types.String `tfsdk:"company_id"`
	Title             types.String `tfsdk:"title"`
	Description       types.String `tfsdk:"description"`
	Status            types.String `tfsdk:"status"`
	AssigneeAgentID   types.String `tfsdk:"assignee_agent_id"`
	ProjectID         types.String `tfsdk:"project_id"`
	GoalID            types.String `tfsdk:"goal_id"`
	Priority          types.String `tfsdk:"priority"`
	ConcurrencyPolicy types.String `tfsdk:"concurrency_policy"`
	CatchUpPolicy     types.String `tfsdk:"catch_up_policy"`
}

func (r *routineResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_routine"
}

func (r *routineResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Routine (scheduled agent work definition). Destroy archives the routine (the API has no hard delete). Triggers are managed separately.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
			"company_id": schema.StringAttribute{
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"title": schema.StringAttribute{Required: true},
			// UseStateForUnknown：理由同 status，但後果嚴重得多。routine 的 description
			// 在慣例上是【刻意不宣告】的——bundle 管理的 routine，以及 40+ 行含模板變數的
			// agent prompt（見 module README 的慣例表、外包 README 的「刻意不納管」）。
			// 少了這個 plan modifier，只要改該 routine 的 title/assignee 等任何其他欄位，
			// description 就會在 plan 變成 unknown，而 buildRoutineUpdateInput 的
			// description 分支沒有 IsUnknown 守衛 ⇒ 送出 "" ⇒ 整份 prompt／bundle 文件被清空。
			// 2026-07-28 對 live zhiri 實測：只改 reflection_sweep 的 title，
			// 一份約 4KB 的 bundle 文件（YAML frontmatter + markdown）整份變 UNKNOWN。
			"description": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"status": schema.StringAttribute{
				Optional:    true,
				Computed:    true, // 未設定時 server 預設 active；避免未知值攤成假 diff
				Description: "active | paused (archived is the destroy state, not configurable).",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"assignee_agent_id": schema.StringAttribute{Optional: true},

			// PCOPS-1 AC#5：重建需要的三個欄位（+ 順手補的兩個 policy）。
			// 全部 Optional+Computed+UseStateForUnknown，理由與 company 的新欄位相同：
			// 給 Default 會把「live 有值但 config 沒宣告」的 routine 拉回預設 ⇒ 假 diff。
			//
			// **刻意仍不管**：variables / env / folder_id / parent_issue_id。
			//   - variables 是一個物件陣列（name/type/label/options/required/defaultValue），
			//     而 live 上有值的兩條都是 **built-in** routine（reflection_sweep、
			//     summarizer_refresh）——那是 paperclip 自己定義的表單 schema，
			//     由 built-in 收編流程帶進來，不該由 tfvars 重寫。納管它等於把上游的
			//     預設值凍結在我們的 repo 裡，升級 paperclip 時會反過來覆寫掉新版。
			//   - env 目前 live 全為 null，沒有需求；folder_id/parent_issue_id 是 issue
			//     組織結構，屬營運資料。
			// 這三類都靠 partial PATCH 被保留，不會因為不管而遺失。
			"project_id": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "routine 產生的 issue 要掛進哪個 project（參照 paperclip_project.id）。" +
					"live 探測：Zhiri 的 chief_daily 掛在 Onboarding project 上；先前不受管，重建會掉。",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"goal_id": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Description:   "routine 對應的 goal（參照 paperclip_goal.id）。",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"priority": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Description:   `產生的 issue 優先級："critical" / "high" / "medium"（server 預設）/ "low"。`,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Validators:    []validator.String{stringvalidator.OneOf("critical", "high", "medium", "low")},
			},
			"concurrency_policy": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: `上一輪還在跑時怎麼辦："coalesce_if_active"（built-in 用）/ ` +
					`"always_enqueue" / "skip_if_active"（Zhiri chief_daily 用）。`,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Validators: []validator.String{
					stringvalidator.OneOf("coalesce_if_active", "always_enqueue", "skip_if_active"),
				},
			},
			"catch_up_policy": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Description:   `錯過排程怎麼辦："skip_missed"（live 全部都是）/ "enqueue_missed_with_cap"。`,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Validators: []validator.String{
					stringvalidator.OneOf("skip_missed", "enqueue_missed_with_cap"),
				},
			},
		},
	}
}

// live 規則（normalizeDraftRoutineStatus 實證）：無 assignee 的 routine 宣告
// status=active 會被 server 靜默降級為 paused → apply 產生 inconsistent-result。
// 在 plan 期就把這條規則變成明確錯誤。
func (r *routineResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg routineResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if cfg.Status.ValueString() == "active" && cfg.AssigneeAgentID.IsNull() {
		resp.Diagnostics.AddError(
			"active routine requires assignee_agent_id",
			"The API silently downgrades an unassigned active routine to paused. Set assignee_agent_id, or declare status = \"paused\".",
		)
	}
}

func (r *routineResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected ProviderData", fmt.Sprintf("expected *client.Client, got %T", req.ProviderData))
		return
	}
	r.client = c
}

func routineToModel(companyID string, rt *client.Routine) routineResourceModel {
	m := routineResourceModel{
		ID:          types.StringValue(rt.ID),
		CompanyID:   types.StringValue(companyID),
		Title:       types.StringValue(rt.Title),
		Description: types.StringValue(rt.Description),
		Status:      types.StringValue(rt.Status),
	}
	if rt.AssigneeAgentId != "" {
		m.AssigneeAgentID = types.StringValue(rt.AssigneeAgentId)
	} else {
		m.AssigneeAgentID = types.StringNull()
	}
	m.ProjectID = nullableString(rt.ProjectID)
	m.GoalID = nullableString(rt.GoalID)
	m.Priority = optionalString(rt.Priority)
	m.ConcurrencyPolicy = optionalString(rt.ConcurrencyPolicy)
	m.CatchUpPolicy = optionalString(rt.CatchUpPolicy)
	return m
}

// buildRoutineUpdateInput diffs plan vs state; 只有變更的欄位進 PATCH body。
// assignee 三態：未變→nil（不送）；清空→JSON null；指定→quoted uuid。
func buildRoutineUpdateInput(plan, state routineResourceModel) client.RoutineUpdateInput {
	var in client.RoutineUpdateInput
	if !plan.Title.Equal(state.Title) {
		v := plan.Title.ValueString()
		in.Title = &v
	}
	// IsUnknown 守衛：與 status 同樣的雙重保險。UseStateForUnknown 已經讓
	// description 在未宣告時保留 state 值，但若將來有人動了 schema，這道守衛
	// 能確保「unknown」永遠不會被翻譯成 ""（那會清掉整份 agent prompt）。
	if !plan.Description.Equal(state.Description) && !plan.Description.IsUnknown() {
		v := plan.Description.ValueString()
		in.Description = &v
	}
	if !plan.Status.Equal(state.Status) && !plan.Status.IsUnknown() {
		v := plan.Status.ValueString()
		in.Status = &v
	}
	if !plan.AssigneeAgentID.Equal(state.AssigneeAgentID) {
		if plan.AssigneeAgentID.IsNull() {
			in.AssigneeAgentId = json.RawMessage("null")
		} else {
			quoted, _ := json.Marshal(plan.AssigneeAgentID.ValueString())
			in.AssigneeAgentId = quoted
		}
	}
	// project/goal 三態同 assignee。但這兩個是 Optional+Computed（assignee 是純
	// Optional），所以多一道 IsUnknown 守衛：unknown 代表這輪還沒定案，送出去
	// 會被 ValueString() 攤成 ""，把有效的連結打斷。
	if v, ok := nullableRaw(plan.ProjectID, state.ProjectID); ok {
		in.ProjectID = v
	}
	if v, ok := nullableRaw(plan.GoalID, state.GoalID); ok {
		in.GoalID = v
	}
	if v, ok := changedString(plan.Priority, state.Priority); ok {
		in.Priority = v
	}
	if v, ok := changedString(plan.ConcurrencyPolicy, state.ConcurrencyPolicy); ok {
		in.ConcurrencyPolicy = v
	}
	if v, ok := changedString(plan.CatchUpPolicy, state.CatchUpPolicy); ok {
		in.CatchUpPolicy = v
	}
	return in
}

// nullableRaw renders the three-state JSON for a nullable uuid reference:
// unchanged/unknown → don't send; null → JSON null (unlink); value → quoted uuid.
func nullableRaw(plan, state types.String) (json.RawMessage, bool) {
	if plan.Equal(state) || plan.IsUnknown() {
		return nil, false
	}
	if plan.IsNull() {
		return json.RawMessage("null"), true
	}
	quoted, _ := json.Marshal(plan.ValueString())
	return quoted, true
}

func (r *routineResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan routineResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	in := client.RoutineCreateInput{Title: plan.Title.ValueString()}
	if !plan.Description.IsNull() && !plan.Description.IsUnknown() {
		in.Description = plan.Description.ValueString()
	}
	if !plan.Status.IsNull() && !plan.Status.IsUnknown() {
		in.Status = plan.Status.ValueString()
	}
	if !plan.AssigneeAgentID.IsNull() && !plan.AssigneeAgentID.IsUnknown() {
		in.AssigneeAgentId = plan.AssigneeAgentID.ValueString()
	}
	// POST /api/companies/{cid}/routines 也吃這五個欄位，所以 create 一次到位，
	// 不需要像 company 那樣補一輪 PATCH。
	if v, ok := stringPtr(plan.ProjectID); ok {
		in.ProjectID = v
	}
	if v, ok := stringPtr(plan.GoalID); ok {
		in.GoalID = v
	}
	if v, ok := stringPtr(plan.Priority); ok {
		in.Priority = *v
	}
	if v, ok := stringPtr(plan.ConcurrencyPolicy); ok {
		in.ConcurrencyPolicy = *v
	}
	if v, ok := stringPtr(plan.CatchUpPolicy); ok {
		in.CatchUpPolicy = *v
	}
	got, err := r.client.CreateRoutine(ctx, plan.CompanyID.ValueString(), in)
	if err != nil {
		resp.Diagnostics.AddError("Create routine failed", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, routineToModel(plan.CompanyID.ValueString(), got))...)
}

func (r *routineResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state routineResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	got, err := r.client.GetRoutine(ctx, state.ID.ValueString())
	if err != nil {
		if client.IsGone(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Read routine failed", err.Error())
		return
	}
	if got.Status == "archived" { // archive 即刪除 → 呈現漂移、計畫重建
		resp.State.RemoveResource(ctx)
		return
	}
	// company_id 以 API 回應為準（GET detail 帶 companyId）——import 走
	// passthrough 只有 id，company_id 靠這裡回填；一般 Read 兩者本就一致。
	companyID := state.CompanyID.ValueString()
	if got.CompanyID != "" {
		companyID = got.CompanyID
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, routineToModel(companyID, got))...)
}

func (r *routineResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state routineResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	got, err := r.client.UpdateRoutine(ctx, state.ID.ValueString(), buildRoutineUpdateInput(plan, state))
	if err != nil {
		resp.Diagnostics.AddError("Update routine failed", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, routineToModel(state.CompanyID.ValueString(), got))...)
}

func (r *routineResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state routineResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.ArchiveRoutine(ctx, state.ID.ValueString()); err != nil && !client.IsGone(err) {
		resp.Diagnostics.AddError("Archive routine failed", err.Error())
	}
}

// ImportState: routine uuid 直通 id；company_id 由 Read 從 GET detail 的
// companyId 回填（見 Read 註解）。
func (r *routineResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}
