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
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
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
	Variables         types.List   `tfsdk:"variables"`
	ResponsibleUserID types.String `tfsdk:"responsible_user_id"`
}

// routineVariableModel — description 樣板 {{name}} 的表單 schema。
//
// default_value 一律用 **string** 承接，真正的型別由 `type` 決定（送出時轉回
// number/boolean）。理由：API 的 defaultValue 是 string|number|boolean 聯集，而
// Terraform 的型別系統沒有聯集型別；硬要表達會逼出三個互斥屬性。字串 + type 轉換
// 讓 tfvars 寫 `default_value = "14"`、送出去是 `14`，且 round-trip 可逆。
type routineVariableModel struct {
	Name         types.String `tfsdk:"name"`
	Type         types.String `tfsdk:"type"`
	Label        types.String `tfsdk:"label"`
	Required     types.Bool   `tfsdk:"required"`
	DefaultValue types.String `tfsdk:"default_value"`
	Options      types.List   `tfsdk:"options"`
}

func routineVariableObjectType() types.ObjectType {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		"name":          types.StringType,
		"type":          types.StringType,
		"label":         types.StringType,
		"required":      types.BoolType,
		"default_value": types.StringType,
		"options":       types.ListType{ElemType: types.StringType},
	}}
}

// defaultValueToString：live 的 defaultValue（JSON 聯集）→ tf 的 string。
// `14` → "14"、`"x"` → "x"、`""` → ""、缺值/null → null。
func defaultValueToString(raw json.RawMessage) types.String {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return types.StringNull()
	}
	if strings.HasPrefix(s, `"`) {
		var out string
		if err := json.Unmarshal(raw, &out); err != nil {
			return types.StringValue(s)
		}
		return types.StringValue(out)
	}
	return types.StringValue(s) // number / boolean 原樣（14、true）
}

// stringToDefaultValue：tf 的 string → API 要的 JSON 值，依 `type` 決定型別。
// 型別對不上（number 欄寫 "abc"）就退回字串——讓 API 的 422 說話，
// 而不是在這裡靜靜猜一個 0。
func stringToDefaultValue(v types.String, varType string) json.RawMessage {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	s := v.ValueString()
	switch varType {
	case "number":
		if _, err := strconv.ParseFloat(s, 64); err == nil {
			return json.RawMessage(s)
		}
	case "boolean":
		if s == "true" || s == "false" {
			return json.RawMessage(s)
		}
	}
	quoted, _ := json.Marshal(s)
	return quoted
}

// routineVariablesToList：live → tf state。
// 空/無變數回 null list（不是空 list）——與「config 沒宣告」對得起來。
func routineVariablesToList(ctx context.Context, vars []client.RoutineVariable) (types.List, diag.Diagnostics) {
	objType := routineVariableObjectType()
	if len(vars) == 0 {
		return types.ListNull(objType), nil
	}
	models := make([]routineVariableModel, 0, len(vars))
	for _, v := range vars {
		m := routineVariableModel{
			Name:         types.StringValue(v.Name),
			Type:         optionalString(v.Type),
			DefaultValue: defaultValueToString(v.DefaultValue),
			Options:      types.ListNull(types.StringType),
		}
		if v.Label != nil && *v.Label != "" {
			m.Label = types.StringValue(*v.Label)
		} else {
			m.Label = types.StringNull()
		}
		if v.Required != nil {
			m.Required = types.BoolValue(*v.Required)
		} else {
			m.Required = types.BoolNull()
		}
		// live 的 options 恆是陣列，空陣列 → null（同上，對得起「沒宣告」）。
		if len(v.Options) > 0 {
			lv, d := types.ListValueFrom(ctx, types.StringType, v.Options)
			if d.HasError() {
				return types.ListNull(objType), d
			}
			m.Options = lv
		}
		models = append(models, m)
	}
	return types.ListValueFrom(ctx, objType, models)
}

// routineVariablesFromList：tf plan → API payload。
func routineVariablesFromList(ctx context.Context, l types.List) ([]client.RoutineVariable, diag.Diagnostics) {
	var diags diag.Diagnostics
	if l.IsNull() || l.IsUnknown() {
		return nil, diags
	}
	var models []routineVariableModel
	diags.Append(l.ElementsAs(ctx, &models, false)...)
	if diags.HasError() {
		return nil, diags
	}
	out := make([]client.RoutineVariable, 0, len(models))
	for _, m := range models {
		v := client.RoutineVariable{
			Name:         m.Name.ValueString(),
			Type:         m.Type.ValueString(),
			DefaultValue: stringToDefaultValue(m.DefaultValue, m.Type.ValueString()),
		}
		if !m.Label.IsNull() && !m.Label.IsUnknown() {
			s := m.Label.ValueString()
			v.Label = &s
		}
		if !m.Required.IsNull() && !m.Required.IsUnknown() {
			b := m.Required.ValueBool()
			v.Required = &b
		}
		if !m.Options.IsNull() && !m.Options.IsUnknown() {
			diags.Append(m.Options.ElementsAs(ctx, &v.Options, false)...)
		}
		out = append(out, v)
	}
	return out, diags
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
			// agent prompt（見共用 module README 的宣告門檻慣例表）。
			// 少了這個 plan modifier，只要改該 routine 的 title/assignee 等任何其他欄位，
			// description 就會在 plan 變成 unknown，而 buildRoutineUpdateInput 的
			// description 分支沒有 IsUnknown 守衛 ⇒ 送出 "" ⇒ 整份 prompt／bundle 文件被清空。
			// 2026-07-28 對真實實例實測：只改某條 built-in routine 的 title，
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

			// 重建需要的三個欄位（+ 順手補的兩個 policy）。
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
					"live 探測：實測有 routine 掛在 project 上；先前不受管，重建會掉。",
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
					`"always_enqueue" / "skip_if_active"。`,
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

			// 負責人（PCOPS-93）：這條 routine 觸發出來的工單、run、子單算在誰名下。
			// 公開觸發（webhook）一律取 routine 的負責人，呼叫端不能指定，所以「誰喊收到
			// 就掛誰名下」只能靠「每人一條 routine、負責人設成本人」做到。
			//
			// Optional+Computed+UseStateForUnknown，理由同上面四個欄位：不宣告 = 沿用
			// live，不產生 diff（built-in routine 的值是 "built-in-bundles"，原樣讀回）。
			// API 限制（Create／Update 的實作照這三條走）：
			//   - POST 不收這個欄位，負責人一律是呼叫者 ⇒ Create 先 POST、有設值再 PATCH。
			//   - PATCH 只收非空字串，沒有「清空」 ⇒ 從 config 拿掉只是不再管理，不會送 null。
			//   - 只有 board（人）能改，且對象必須是該公司的 active 成員，否則 422。
			"responsible_user_id": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "routine 觸發出來的工單與 run 掛在誰名下（user id）。" +
					"不宣告 = 沿用 live。建立時 API 一律先設成呼叫者，provider 再補一次 PATCH。",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
			},

			// description 樣板 {{name}} 的表單 schema。
			//
			// 上面那段「刻意仍不管 variables」的理由（別把上游 built-in 的預設值凍進
			// 我們的 repo）**只對 built-in routine 成立**，而它靠的機制其實是
			// Optional+Computed 而不是「整個不做 schema」：沒宣告 → UseStateForUnknown
			// → partial PATCH 保留 live 值，一個位元組都不會被我們重寫。
			//
			// 實測證明「完全不做」是錯的：**operator 手寫**的 routine 一樣會用樣板變數，
			// 而重建時 POST/PATCH 帶 description 卻沒帶 variables ⇒ API 422
			// "Scheduled routines require defaults for required variables"。
			// 也就是不管 variables ⇒ 這條 routine 根本重建不出來。
			"variables": schema.ListNestedAttribute{
				Optional:      true,
				Computed:      true,
				Description:   "description 裡 {{name}} 樣板的表單 schema。不宣告 = 沿用 live（built-in routine 就靠這個不被重寫）。",
				PlanModifiers: []planmodifier.List{listplanmodifier.UseStateForUnknown()},
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"name": schema.StringAttribute{
							Required:    true,
							Description: "樣板變數名，對應 description 裡的 {{name}}。API pattern：^[A-Za-z][A-Za-z0-9_]*$。",
						},
						"type": schema.StringAttribute{
							Optional: true,
							Computed: true,
							Validators: []validator.String{
								stringvalidator.OneOf("text", "textarea", "number", "boolean", "select", "date"),
							},
						},
						"label": schema.StringAttribute{Optional: true, Computed: true},
						"required": schema.BoolAttribute{
							Optional: true,
							Computed: true,
							Description: "required=true 的變數在 scheduled routine 上**必須**有 default_value，" +
								"否則 API 422（排程觸發時沒有人可以填表單）。",
						},
						"default_value": schema.StringAttribute{
							Optional: true,
							Computed: true,
							Description: "一律寫成字串；送出時依 type 轉回 number/boolean。" +
								`type="number" 就寫 "14"，type="text" 的空預設就寫 ""。`,
						},
						"options": schema.ListAttribute{
							Optional:    true,
							Computed:    true,
							ElementType: types.StringType,
							Description: `type="select" 的選項。`,
						},
					},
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

func routineToModel(ctx context.Context, companyID string, rt *client.Routine) (routineResourceModel, diag.Diagnostics) {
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
	m.ResponsibleUserID = nullableString(rt.ResponsibleUserID)
	vars, diags := routineVariablesToList(ctx, rt.Variables)
	m.Variables = vars
	return m, diags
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
	// changedString 已經擋掉 unknown 與 null（stringPtr）：null 不能送（API 不收），
	// unknown 送出去會被攤成 ""（API 422）。
	if v, ok := changedString(plan.ResponsibleUserID, state.ResponsibleUserID); ok {
		in.ResponsibleUserID = v
	}
	return in
}

// responsibleUserPatch：Create 在 POST 之後要不要補一次 PATCH。
// POST 不收 responsibleUserId（負責人一律是呼叫者），所以只要 config 指定的值跟
// POST 回來的不一樣就得補；一樣（例如指定的就是呼叫者本人）就省掉這次寫入。
func responsibleUserPatch(planned types.String, created *client.Routine) (*string, bool) {
	want, ok := stringPtr(planned)
	if !ok {
		return nil, false
	}
	if created.ResponsibleUserID != nil && *created.ResponsibleUserID == *want {
		return nil, false
	}
	return want, true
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
	// variables 與 description 必須在**同一個 POST** 裡送出：帶了 {{x}} 樣板卻
	// 沒帶對應的 required 變數預設值，server 當場 422（不是事後 PATCH 補得回來的）。
	vars, d := routineVariablesFromList(ctx, plan.Variables)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	in.Variables = vars
	got, err := r.client.CreateRoutine(ctx, plan.CompanyID.ValueString(), in)
	if err != nil {
		resp.Diagnostics.AddError("Create routine failed", err.Error())
		return
	}
	// 先把建好的 routine 寫進 state，再補負責人的 PATCH：PATCH 失敗時（例如對象不是
	// active 成員 ⇒ 422）routine 已經存在，不寫 state 就會變成 TF 不認得的孤兒。
	// 寫了 state 又回報錯誤，Terraform 會把它標成 tainted，下次 apply 重建。
	m, d := routineToModel(ctx, plan.CompanyID.ValueString(), got)
	resp.Diagnostics.Append(d...)
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	want, needPatch := responsibleUserPatch(plan.ResponsibleUserID, got)
	if !needPatch {
		return
	}
	patched, err := r.client.UpdateRoutine(ctx, got.ID, client.RoutineUpdateInput{ResponsibleUserID: want})
	if err != nil {
		resp.Diagnostics.AddError(
			"Set routine responsible user failed",
			fmt.Sprintf("routine %s was created (responsible user = API caller) but PATCH responsibleUserId=%s failed: %s",
				got.ID, *want, err.Error()),
		)
		return
	}
	m, d = routineToModel(ctx, plan.CompanyID.ValueString(), patched)
	resp.Diagnostics.Append(d...)
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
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
	m, d := routineToModel(ctx, companyID, got)
	resp.Diagnostics.Append(d...)
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}

func (r *routineResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state routineResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	in := buildRoutineUpdateInput(plan, state)
	// variables 的三態與其他欄位一致：沒變／unknown → 不送（partial PATCH 保留
	// live 值，built-in routine 靠這條不被重寫）；有變 → 整份送出。
	if !plan.Variables.Equal(state.Variables) && !plan.Variables.IsUnknown() {
		vars, d := routineVariablesFromList(ctx, plan.Variables)
		resp.Diagnostics.Append(d...)
		if resp.Diagnostics.HasError() {
			return
		}
		raw, err := json.Marshal(vars) // null list → "null"；空 list → "[]"（清空）
		if err != nil {
			resp.Diagnostics.AddError("Encode routine variables failed", err.Error())
			return
		}
		in.Variables = raw
	}
	got, err := r.client.UpdateRoutine(ctx, state.ID.ValueString(), in)
	if err != nil {
		resp.Diagnostics.AddError("Update routine failed", err.Error())
		return
	}
	m, d := routineToModel(ctx, state.CompanyID.ValueString(), got)
	resp.Diagnostics.Append(d...)
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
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
