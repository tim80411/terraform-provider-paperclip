// internal/provider/agent_resource.go
// paperclip_agent resource: declarative CRUD + import over the
// /api/companies/{cid}/agents + /api/agents/{id}(+/skills/sync) endpoints.
//
// The load-bearing concern here is adapterConfig: an OPAQUE bag where paperclip
// itself stores paperclipSkillSync + instructions* + unknown keys alongside the
// four keys this provider manages (model/engine/chrome/env). Update must GET the
// current bag, overlay only the managed keys (client.MergeAdapterConfig), and
// PATCH with replaceAdapterConfig=false so nothing paperclip owns is wiped.
package provider

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/tim80411/terraform-provider-paperclip/internal/client"
)

// defaultAdapterType is what an agent gets when `adapter_type` is not declared.
// live 探測：Zhiri 的 CEO + engineers 都是 "claude_local"，但 Bloom 是 "cursor"
// —— 所以它不能永遠寫死，只能當「沒宣告時的預設」（見 adapter_type 屬性）。
const defaultAdapterType = "claude_local"

// adapterAttrTypes / envSecretRefAttrTypes describe the nested `adapter` object
// and the per-env-var injection the TF side models as {secret_id | value}:
// exactly one is set. live 有兩種形狀 —— secret_ref（多數）與 plain（2026-07-28
// 探測：外包收單助理的 GDRIVE_PARENT_ID）。env 是受管 key，Update 會整塊取代，
// 所以表達不了 plain 會讓該變數在第一次 apply 時消失。
var envSecretRefAttrTypes = map[string]attr.Type{
	"secret_id": types.StringType,
	"value":     types.StringType,
}

var adapterAttrTypes = map[string]attr.Type{
	"model":  types.StringType,
	"engine": types.StringType,
	"chrome": types.BoolType,
	"env":    types.MapType{ElemType: types.ObjectType{AttrTypes: envSecretRefAttrTypes}},
}

// instructionsAttrTypes describes the nested `instructions` object: the agent's
// AGENTS.md (and friends) as a path→content map, so the agent's persona lives in
// the repo and `terraform apply` plants it.
var instructionsAttrTypes = map[string]attr.Type{
	"entry_file": types.StringType,
	"files":      types.MapType{ElemType: types.StringType},
}

type agentResource struct {
	client *client.Client
}

func NewAgentResource() resource.Resource { return &agentResource{} }

type agentResourceModel struct {
	ID            types.String `tfsdk:"id"`
	CompanyID     types.String `tfsdk:"company_id"`
	Name          types.String `tfsdk:"name"`
	Role          types.String `tfsdk:"role"`
	Title         types.String `tfsdk:"title"`
	Icon          types.String `tfsdk:"icon"`
	Capabilities  types.String `tfsdk:"capabilities"`
	ReportsTo     types.String `tfsdk:"reports_to"`
	DesiredSkills types.List   `tfsdk:"desired_skills"`
	AdapterType   types.String `tfsdk:"adapter_type"`
	Adapter       types.Object `tfsdk:"adapter"`
	Instructions  types.Object `tfsdk:"instructions"`
}

// instructionsModel decodes the nested `instructions` object.
type instructionsModel struct {
	EntryFile types.String `tfsdk:"entry_file"`
	Files     types.Map    `tfsdk:"files"`
}

// adapterModel decodes the nested `adapter` object.
type adapterModel struct {
	Model  types.String `tfsdk:"model"`
	Engine types.String `tfsdk:"engine"`
	Chrome types.Bool   `tfsdk:"chrome"`
	Env    types.Map    `tfsdk:"env"`
}

type envSecretRefModel struct {
	SecretID types.String `tfsdk:"secret_id"`
	Value    types.String `tfsdk:"value"`
}

func (r *agentResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_agent"
}

func (r *agentResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A paperclip agent within a company. Manages identity (name/role/title/icon/" +
			"capabilities), chain-of-command (reports_to), the adapter config (model/engine/chrome/env), and " +
			"desired skills. The adapter config is merged server-side so paperclip-owned keys " +
			"(skill sync, instruction pointers) survive updates.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"company_id": schema.StringAttribute{
				Required:      true,
				Description:   "父 company 的 id。agent 不能跨 company 搬動，改這個欄位會整個重建。",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"name": schema.StringAttribute{Required: true},
			"role": schema.StringAttribute{
				Optional:    true,
				Description: `agent 角色，例如 "ceo" / "engineer" / "general"。`,
			},
			"title": schema.StringAttribute{Optional: true},
			"icon": schema.StringAttribute{
				Optional: true,
				Description: "圖示。live 探測：這是受限的 enum（bot|cpu|brain|zap|rocket|code|terminal|shield|" +
					"eye|search|wrench|hammer|lightbulb|sparkles|star|heart|flame|bug|cog|database|globe|lock|" +
					"mail|message-square|file-code|git-branch|package|puzzle|target|wand|atom|circuit-board|" +
					"radar|swords|telescope|microscope|crown|gem|hexagon|pentagon|fingerprint）。非法值由 API 擋下。",
			},
			"capabilities": schema.StringAttribute{
				Optional:    true,
				Description: "agent 能力描述。live 探測：這是「單一字串」（不是清單）——一段說明文字。",
			},
			"reports_to": schema.StringAttribute{
				Optional: true,
				Description: "上級 agent 的 id（參照另一個 paperclip_agent.id）。根 agent 留空（null）。" +
					"Terraform 的依賴圖會自動確保上級先建立。把已設定的 reports_to 從 config 移除（改回 null）" +
					"會送出 JSON null，讓 agent 重新變回根 agent（live 實證 2026-07-22），無須重建。",
			},
			"desired_skills": schema.ListAttribute{
				Optional:    true,
				ElementType: types.StringType,
				Description: "要掛給 agent 的 skill 參照清單（例如 \"paperclipai/paperclip/paperclip-board\"）。" +
					"Create/Update 後透過 POST /api/agents/{id}/skills/sync 套用；寫入 " +
					"adapterConfig.paperclipSkillSync.desiredSkills。skill 必須已存在於 company（未知參照 API 回 422）。",
			},
			"adapter_type": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: `agent 的 adapter 種類，例如 "claude_local"（預設）或 "cursor"。` +
					"未宣告時：新建的 agent 取預設 " + defaultAdapterType + "，既有 agent 沿用 live 的值" +
					"（Optional+Computed + UseStateForUnknown，所以不會對既有設定產生假 diff）。" +
					"改這個欄位是就地 PATCH，不需要重建（live 實測 cursor→claude_local 可行）。",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"instructions": schema.SingleNestedAttribute{
				Optional: true,
				Description: "agent 的指令檔（AGENTS.md 等），path → 內容。宣告之後這個 agent 的人格就由 " +
					"repo 決定：apply 會把檔案種進 live，agent 在 live 端的改動會在下次 plan 顯示為 drift。" +
					"**不宣告就完全不管**（Read 會整塊跳過，也不會產生 diff）——既有設定不受影響。" +
					"移除整個區塊代表「不再管理」，不會刪掉 live 上的檔案。",
				Attributes: map[string]schema.Attribute{
					"entry_file": schema.StringAttribute{
						Optional: true,
						Computed: true,
						Description: "被注入 system prompt 的進入點檔名（live 全部是 AGENTS.md）。" +
							"未指定時由 paperclip 決定，並讀回填入 state。" +
							"注意：只有 entry 檔進 system prompt，其餘檔案（例如 History.md）不進，" +
							"改它們不會輪替 warm ACP session。",
						PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
					},
					"files": schema.MapAttribute{
						Required:    true,
						ElementType: types.StringType,
						Description: "key 是檔案路徑（例如 \"AGENTS.md\"），值是完整內容。" +
							"搭配 module 的 instructions_dir 慣例時由 fileset()+file() 產生。",
					},
				},
			},
			"adapter": schema.SingleNestedAttribute{
				Optional:    true,
				Description: "adapter 設定。只有這裡列出的 key 由 provider 管理；paperclip 自己維護的 key（skill 同步、指令檔路徑等）在 Update 時會被保留。",
				Attributes: map[string]schema.Attribute{
					"model":  schema.StringAttribute{Required: true, Description: `模型 id，例如 "claude-opus-4-8"。`},
					"engine": schema.StringAttribute{Optional: true},
					"chrome": schema.BoolAttribute{Optional: true, Description: "是否啟用 chrome 工具。"},
					"env": schema.MapNestedAttribute{
						Optional: true,
						Description: "環境變數注入。key 是環境變數名；值是 secret 參照（secret_id）" +
							"或明文（value），兩者恰好擇一。分別序列化成 live 的 secret_ref / plain 形狀。",
						NestedObject: schema.NestedAttributeObject{
							Attributes: map[string]schema.Attribute{
								"secret_id": schema.StringAttribute{
									Optional:    true,
									Description: "被參照的 paperclip_company_secret.id。與 value 互斥。",
									Validators: []validator.String{
										stringvalidator.ExactlyOneOf(
											path.MatchRelative().AtParent().AtName("secret_id"),
											path.MatchRelative().AtParent().AtName("value"),
										),
									},
								},
								"value": schema.StringAttribute{
									Optional:    true,
									Description: "明文環境變數值（非敏感資料）。與 secret_id 互斥。",
								},
							},
						},
					},
				},
			},
		},
	}
}

func (r *agentResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *agentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan agentResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	managed, diags := buildManagedAdapterConfig(ctx, plan.Adapter)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	adapterType := defaultAdapterType
	if !plan.AdapterType.IsNull() && !plan.AdapterType.IsUnknown() {
		adapterType = plan.AdapterType.ValueString()
	}

	bundle, diags := buildInstructionsBundleInput(ctx, plan.Instructions)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	in := client.AgentCreateInput{
		Name:               plan.Name.ValueString(),
		AdapterType:        adapterType,
		AdapterConfig:      managed,
		InstructionsBundle: bundle,
	}
	if !plan.Role.IsNull() {
		in.Role = plan.Role.ValueString()
	}
	if !plan.Title.IsNull() {
		in.Title = plan.Title.ValueString()
	}
	if !plan.Icon.IsNull() {
		in.Icon = plan.Icon.ValueString()
	}
	if !plan.Capabilities.IsNull() {
		in.Capabilities = plan.Capabilities.ValueString()
	}
	if !plan.ReportsTo.IsNull() {
		v := plan.ReportsTo.ValueString()
		in.ReportsTo = &v
	}

	got, err := r.client.CreateAgent(ctx, plan.CompanyID.ValueString(), in)
	if err != nil {
		resp.Diagnostics.AddError("Create agent failed", err.Error())
		return
	}

	// desired_skills 一律走 skills/sync（Create 與 Update 統一路徑）。
	if diags := r.syncSkills(ctx, got.ID, plan.DesiredSkills); diags.HasError() {
		resp.Diagnostics.Append(diags...)
		return
	}

	// state = plan + computed id：我們送出的欄位都會被 server 原樣回存，無須讀回覆寫
	// （沿用 company/secret 骨架：只有 id 是 computed，其餘信任 plan，避免 apply 後不一致）。
	state := plan
	state.ID = types.StringValue(got.ID)
	state.AdapterType = types.StringValue(got.AdapterType)

	// entry_file 是 Computed：沒宣告時由 paperclip 決定，一定要讀回，
	// 否則 state 留著 unknown → apply 後 "value is unknown" 錯誤。
	instr, diags := r.resolveInstructions(ctx, got.ID, plan.Instructions)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	state.Instructions = instr

	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *agentResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state agentResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	got, err := r.client.GetAgent(ctx, state.ID.ValueString())
	if err != nil {
		if client.IsGone(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Read agent failed", err.Error())
		return
	}
	model, diags := agentFromAPI(ctx, got, state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// instructions 只在「已納管」時才讀回。state 是 null 代表沒宣告這個區塊 ——
	// 那就整塊跳過：既省掉 1+N 次 API 呼叫，也保證既有的 21 個 resource
	// 不會因為補了這個 schema 就冒出假 diff（PCOPS-1 AC#8）。
	if !state.Instructions.IsNull() {
		instr, d := r.readInstructions(ctx, got.ID)
		resp.Diagnostics.Append(d...)
		if resp.Diagnostics.HasError() {
			return
		}
		model.Instructions = instr
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, model)...)
}

func (r *agentResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state agentResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	in := buildAgentUpdateInput(plan, state)

	// adapter 有變 → GET 現有 adapterConfig，疊上 plan 管理的 key（保留未管 key），
	// 並處理「從 config 移除某管理 key」的清除（見 buildAdapterConfigPatch）。
	if !plan.Adapter.Equal(state.Adapter) {
		current, err := r.client.GetAgent(ctx, state.ID.ValueString())
		if err != nil {
			resp.Diagnostics.AddError("Update agent failed (reading current adapterConfig)", err.Error())
			return
		}
		planManaged, diags := buildManagedAdapterConfig(ctx, plan.Adapter)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		priorManaged, diags := buildManagedAdapterConfig(ctx, state.Adapter)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		cfg, replace := buildAdapterConfigPatch(current.AdapterConfig, planManaged, priorManaged)
		in.AdapterConfig = cfg
		in.ReplaceAdapterConfig = &replace
	}

	if !agentUpdateInputEmpty(in) {
		if _, err := r.client.UpdateAgent(ctx, state.ID.ValueString(), in); err != nil {
			resp.Diagnostics.AddError("Update agent failed", err.Error())
			return
		}
	}

	if !plan.DesiredSkills.Equal(state.DesiredSkills) {
		if diags := r.syncSkills(ctx, state.ID.ValueString(), plan.DesiredSkills); diags.HasError() {
			resp.Diagnostics.Append(diags...)
			return
		}
	}

	// state = plan + 既有 id（沿用骨架：信任 plan，避免 apply 後不一致）。
	newState := plan
	newState.ID = state.ID

	if !plan.Instructions.Equal(state.Instructions) {
		if diags := r.applyInstructions(ctx, state.ID.ValueString(), plan.Instructions, state.Instructions); diags.HasError() {
			resp.Diagnostics.Append(diags...)
			return
		}
		instr, diags := r.resolveInstructions(ctx, state.ID.ValueString(), plan.Instructions)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		newState.Instructions = instr
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, newState)...)
}

func (r *agentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state agentResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.DeleteAgent(ctx, state.ID.ValueString()); err != nil && !client.IsGone(err) {
		resp.Diagnostics.AddError("Delete agent failed", err.Error())
	}
}

// ImportState 用單純的 passthrough id：live 探測 GET /api/agents/{id} 可獨立運作
// （不像 secret 需要 company_id 複合鍵），company_id 由 Read 從 API 回填。
func (r *agentResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// syncSkills applies desired_skills via skills/sync. A null list means "not
// managed here" → skip entirely (don't clobber whatever paperclip has); an
// explicit (possibly empty) list is applied as-is.
func (r *agentResource) syncSkills(ctx context.Context, id string, list types.List) diag.Diagnostics {
	var diags diag.Diagnostics
	if list.IsNull() || list.IsUnknown() {
		return diags
	}
	var skills []string
	diags.Append(list.ElementsAs(ctx, &skills, false)...)
	if diags.HasError() {
		return diags
	}
	if err := r.client.SyncAgentSkills(ctx, id, skills); err != nil {
		diags.AddError("Sync agent skills failed", err.Error())
	}
	return diags
}

// secretRef renders a TF `{ secret_id }` into the live secret_ref shape the API
// stores. Sending all five fields (not just secretId) keeps read-back drift-free.
func secretRef(id string) map[string]any {
	return map[string]any{
		"type":                   "secret_ref",
		"version":                "latest",
		"secretId":               id,
		"projectionClass":        "unclassified",
		"projectionAllowlistKey": nil,
	}
}

// plainRef renders a TF `{ value }` into the live plain-env shape. live 只帶
// {type,value} 兩個欄位（2026-07-28 探測：收單助理 GDRIVE_PARENT_ID），多送
// 欄位會造成 read-back 漂移，所以這裡刻意只給兩個。
func plainRef(v string) map[string]any {
	return map[string]any{
		"type":  "plain",
		"value": v,
	}
}

// buildManagedAdapterConfig turns the nested `adapter` object into the
// provider-managed subset of adapterConfig ({model,engine,chrome,env}). Only
// keys the user actually set are included; the rest of the bag is preserved by
// MergeAdapterConfig at PATCH time (Update) or injected by paperclip (Create).
func buildManagedAdapterConfig(ctx context.Context, adapterObj types.Object) (map[string]any, diag.Diagnostics) {
	var diags diag.Diagnostics
	managed := map[string]any{}
	if adapterObj.IsNull() || adapterObj.IsUnknown() {
		return managed, diags
	}
	var am adapterModel
	diags.Append(adapterObj.As(ctx, &am, basetypes.ObjectAsOptions{})...)
	if diags.HasError() {
		return managed, diags
	}
	if !am.Model.IsNull() {
		managed["model"] = am.Model.ValueString()
	}
	if !am.Engine.IsNull() {
		managed["engine"] = am.Engine.ValueString()
	}
	if !am.Chrome.IsNull() {
		managed["chrome"] = am.Chrome.ValueBool()
	}
	if !am.Env.IsNull() && !am.Env.IsUnknown() {
		var envMap map[string]envSecretRefModel
		diags.Append(am.Env.ElementsAs(ctx, &envMap, false)...)
		if diags.HasError() {
			return managed, diags
		}
		envOut := map[string]any{}
		for name, ref := range envMap {
			// schema 的 ExactlyOneOf 保證兩者恰好擇一；這裡以 value 優先判斷。
			if !ref.Value.IsNull() && !ref.Value.IsUnknown() {
				envOut[name] = plainRef(ref.Value.ValueString())
				continue
			}
			envOut[name] = secretRef(ref.SecretID.ValueString())
		}
		managed["env"] = envOut
	}
	return managed, diags
}

// buildAgentUpdateInput returns an update input carrying ONLY the changed scalar
// fields (spec §6.3). adapterConfig is handled separately in Update (it needs a
// live GET + MergeAdapterConfig), never here.
func buildAgentUpdateInput(plan, state agentResourceModel) client.AgentUpdateInput {
	var in client.AgentUpdateInput
	if !plan.Name.Equal(state.Name) {
		v := plan.Name.ValueString()
		in.Name = &v
	}
	if !plan.Role.Equal(state.Role) {
		v := plan.Role.ValueString()
		in.Role = &v
	}
	if !plan.Title.Equal(state.Title) {
		v := plan.Title.ValueString()
		in.Title = &v
	}
	if !plan.Icon.Equal(state.Icon) {
		v := plan.Icon.ValueString()
		in.Icon = &v
	}
	if !plan.Capabilities.Equal(state.Capabilities) {
		v := plan.Capabilities.ValueString()
		in.Capabilities = &v
	}
	// adapter_type 是 Optional+Computed：config 沒宣告時 plan 會沿用 state（UseStateForUnknown），
	// 兩者相等 → 不送。unknown 代表這輪還沒定案，也不送（下次 plan 會定案）。
	if !plan.AdapterType.IsUnknown() && !plan.AdapterType.IsNull() && !plan.AdapterType.Equal(state.AdapterType) {
		v := plan.AdapterType.ValueString()
		in.AdapterType = &v
	}
	// reports_to 三態（見 client.AgentUpdateInput.ReportsTo 說明）：
	//   未變 → 不送（保留現況）；改成值 → 送 JSON 字串；由值改回 null → 送 JSON null（回到根）。
	if !plan.ReportsTo.Equal(state.ReportsTo) {
		if plan.ReportsTo.IsNull() {
			in.ReportsTo = json.RawMessage("null")
		} else {
			b, _ := json.Marshal(plan.ReportsTo.ValueString())
			in.ReportsTo = json.RawMessage(b)
		}
	}
	return in
}

// buildAdapterConfigPatch computes the adapterConfig payload + replaceAdapterConfig
// flag for an Update where the `adapter` block changed. It answers two needs at once:
//
//   - ADD/CHANGE a managed key (model/engine/chrome/env): overlay the plan's managed
//     keys onto the live bag via MergeAdapterConfig (preserving every unmanaged key)
//     and PATCH with replaceAdapterConfig=false — the pre-existing, working path.
//   - CLEAR a managed key (present in PRIOR STATE's adapter, dropped from the plan):
//     REMOVE it from the computed bag and switch to replaceAdapterConfig=true.
//
// Why the split: live probe (2026-07-22) proved a partial merge (replaceAdapterConfig
// =false) with a `null` value clears SCALAR keys (chrome/engine) but is SILENTLY
// IGNORED for the object key `env` — the server deep-merges and treats a null RHS as
// "no change" for object values. A full-config replace (built from the live bag minus
// the cleared keys) removes ALL managed keys uniformly while preserving the unmanaged
// ones (paperclipSkillSync, instructions*, unknown keys), and is idempotent.
//
// `current` is the freshly-GET'd live bag; it is never mutated (MergeAdapterConfig
// returns a fresh copy and we only delete from that copy). Only keys the provider
// manages are ever removed — priorManaged/planManaged come from buildManagedAdapterConfig,
// which never surfaces a server-owned key.
//
// WHOLE-BLOCK REMOVAL (adapter = null in the plan): planManaged is {} so EVERY prior
// managed key — including the Required-within-block `model` — is deleted and the PATCH
// replaces the config with a model-less bag (only the paperclip-owned keys survive).
// This is INTENTIONAL and probe-verified: live probe 2026-07-22 against a scratch agent
// showed PATCH replaceAdapterConfig=true with a bag omitting `model` returns 200 — the
// agent converges to a model-less state (matching Reflection Coach, which runs with no
// adapter at all) while paperclipSkillSync + instructions* are preserved. Do NOT instead
// exclude `model` from the clearable set: that would leave the live `model` set while
// state has adapter=null, producing a permanent phantom diff on the next Read (strictly
// worse). See TestAccAgentResource_removeAdapterBlock for the convergence acceptance pin.
func buildAdapterConfigPatch(current, planManaged, priorManaged map[string]any) (map[string]any, bool) {
	merged := client.MergeAdapterConfig(current, planManaged)
	replace := false
	for k := range priorManaged {
		if _, stillManaged := planManaged[k]; !stillManaged {
			delete(merged, k)
			replace = true
		}
	}
	return merged, replace
}

func agentUpdateInputEmpty(in client.AgentUpdateInput) bool {
	return in.Name == nil && in.Role == nil && in.Title == nil && in.Icon == nil &&
		in.Capabilities == nil && in.ReportsTo == nil && in.AdapterConfig == nil &&
		in.AdapterType == nil
}

// buildInstructionsBundleInput turns the nested `instructions` object into the
// create-time `instructionsBundle` body. nil (not an empty struct) when the block
// is absent, so the field is omitted entirely and paperclip plants its own default.
func buildInstructionsBundleInput(ctx context.Context, obj types.Object) (*client.InstructionsBundleInput, diag.Diagnostics) {
	var diags diag.Diagnostics
	if obj.IsNull() || obj.IsUnknown() {
		return nil, diags
	}
	var im instructionsModel
	diags.Append(obj.As(ctx, &im, basetypes.ObjectAsOptions{})...)
	if diags.HasError() {
		return nil, diags
	}
	files := map[string]string{}
	if !im.Files.IsNull() && !im.Files.IsUnknown() {
		diags.Append(im.Files.ElementsAs(ctx, &files, false)...)
		if diags.HasError() {
			return nil, diags
		}
	}
	out := &client.InstructionsBundleInput{Files: files}
	if !im.EntryFile.IsNull() && !im.EntryFile.IsUnknown() {
		out.EntryFile = im.EntryFile.ValueString()
	}
	return out, diags
}

// instructionsFilesOf extracts just the path→content map (empty when the block
// is absent/unknown).
func instructionsFilesOf(ctx context.Context, obj types.Object) (map[string]string, diag.Diagnostics) {
	var diags diag.Diagnostics
	files := map[string]string{}
	if obj.IsNull() || obj.IsUnknown() {
		return files, diags
	}
	var im instructionsModel
	diags.Append(obj.As(ctx, &im, basetypes.ObjectAsOptions{})...)
	if diags.HasError() || im.Files.IsNull() || im.Files.IsUnknown() {
		return files, diags
	}
	diags.Append(im.Files.ElementsAs(ctx, &files, false)...)
	return files, diags
}

// applyInstructions reconciles the plan's files onto live.
//
// ⚠️ 為什麼是「逐檔 PUT/DELETE」而不是一次 PATCH：`PATCH /api/agents/{id}` 的
// schema 有 `instructionsBundle` 欄位，但 live 實測它是 **silent no-op**——回 200
// 而檔案內容原封不動（2026-07-29 scratch agent：送 7 bytes 的新內容，讀回還是舊的
// 6 bytes）。照 schema 寫會得到一個「apply 成功但什麼都沒發生」的 bug。
//
// 刪除範圍刻意限縮在「**prior state 有、plan 沒有**」的檔案：TF 只清理自己種過的東西。
// live 上多出來的檔案（agent 自己寫的、其他 session 放的）不會被 apply 掃掉。
// 整個區塊從 config 移除 → plan 為 null → 一個檔都不刪，語意是「不再管理」而非「清空」。
func (r *agentResource) applyInstructions(ctx context.Context, agentID string, plan, prior types.Object) diag.Diagnostics {
	var diags diag.Diagnostics

	planFiles, d := instructionsFilesOf(ctx, plan)
	diags.Append(d...)
	priorFiles, d := instructionsFilesOf(ctx, prior)
	diags.Append(d...)
	if diags.HasError() {
		return diags
	}

	for p, content := range planFiles {
		if old, ok := priorFiles[p]; ok && old == content {
			continue
		}
		if err := r.client.PutInstructionsFile(ctx, agentID, p, content); err != nil {
			diags.AddError("Write agent instructions file failed", p+": "+err.Error())
			return diags
		}
	}

	if !plan.IsNull() && !plan.IsUnknown() {
		for p := range priorFiles {
			if _, still := planFiles[p]; still {
				continue
			}
			if err := r.client.DeleteInstructionsFile(ctx, agentID, p); err != nil && !client.IsGone(err) {
				diags.AddError("Delete agent instructions file failed", p+": "+err.Error())
				return diags
			}
		}
	}

	// entry_file 必須在檔案寫完之後才切——目標檔要先存在。
	var pm instructionsModel
	if !plan.IsNull() && !plan.IsUnknown() {
		diags.Append(plan.As(ctx, &pm, basetypes.ObjectAsOptions{})...)
		if diags.HasError() {
			return diags
		}
		if !pm.EntryFile.IsNull() && !pm.EntryFile.IsUnknown() {
			if err := r.client.SetInstructionsEntryFile(ctx, agentID, pm.EntryFile.ValueString()); err != nil {
				diags.AddError("Set instructions entry file failed", err.Error())
			}
		}
	}
	return diags
}

// resolveInstructions returns the post-write state object: files come from the
// plan (state=plan, matching the rest of this resource) but entry_file is read
// back from live because it is Computed — leaving it unknown would blow up with
// "value is unknown" after apply.
func (r *agentResource) resolveInstructions(ctx context.Context, agentID string, plan types.Object) (types.Object, diag.Diagnostics) {
	var diags diag.Diagnostics
	if plan.IsNull() || plan.IsUnknown() {
		return types.ObjectNull(instructionsAttrTypes), diags
	}
	var im instructionsModel
	diags.Append(plan.As(ctx, &im, basetypes.ObjectAsOptions{})...)
	if diags.HasError() {
		return types.ObjectNull(instructionsAttrTypes), diags
	}
	if im.EntryFile.IsNull() || im.EntryFile.IsUnknown() {
		bundle, err := r.client.GetInstructionsBundle(ctx, agentID)
		if err != nil {
			diags.AddError("Read instructions bundle failed", err.Error())
			return types.ObjectNull(instructionsAttrTypes), diags
		}
		im.EntryFile = optionalString(bundle.EntryFile)
	}
	obj, d := types.ObjectValue(instructionsAttrTypes, map[string]attr.Value{
		"entry_file": im.EntryFile,
		"files":      im.Files,
	})
	diags.Append(d...)
	return obj, diags
}

// readInstructions rebuilds the whole block from live: bundle metadata + one GET
// per file for the contents. Virtual files are skipped — they are synthesised by
// paperclip, not stored, so TF can neither own nor write them.
func (r *agentResource) readInstructions(ctx context.Context, agentID string) (types.Object, diag.Diagnostics) {
	var diags diag.Diagnostics
	bundle, err := r.client.GetInstructionsBundle(ctx, agentID)
	if err != nil {
		diags.AddError("Read instructions bundle failed", err.Error())
		return types.ObjectNull(instructionsAttrTypes), diags
	}
	fileAttrs := map[string]attr.Value{}
	for _, f := range bundle.Files {
		if f.Virtual {
			continue
		}
		content, err := r.client.GetInstructionsFile(ctx, agentID, f.Path)
		if err != nil {
			diags.AddError("Read instructions file failed", f.Path+": "+err.Error())
			return types.ObjectNull(instructionsAttrTypes), diags
		}
		fileAttrs[f.Path] = types.StringValue(content)
	}
	filesMap, d := types.MapValue(types.StringType, fileAttrs)
	diags.Append(d...)
	obj, d := types.ObjectValue(instructionsAttrTypes, map[string]attr.Value{
		"entry_file": optionalString(bundle.EntryFile),
		"files":      filesMap,
	})
	diags.Append(d...)
	return obj, diags
}

// agentFromAPI maps a GET response onto resource state (Read + Import). It
// reflects server truth for every attribute so drift is detectable and import
// round-trips; desired_skills is reconciled against `base` so a server with no
// skills doesn't churn a null↔[] diff.
func agentFromAPI(ctx context.Context, got *client.Agent, base agentResourceModel) (agentResourceModel, diag.Diagnostics) {
	var diags diag.Diagnostics
	m := agentResourceModel{
		ID:        types.StringValue(got.ID),
		CompanyID: types.StringValue(got.CompanyID),
		Name:      types.StringValue(got.Name),
		Role:      optionalString(got.Role),
		Title:     optionalString(got.Title),
		Icon:      optionalString(got.Icon),
	}
	m.Capabilities = optionalString(got.Capabilities)
	m.ReportsTo = optionalString(got.ReportsTo)
	m.AdapterType = optionalString(got.AdapterType)

	// instructions 預設沿用 base：Read 只在「已納管」時才覆寫它（見 Read）。
	// 這裡不能留零值 types.Object{} —— 那是無型別的 object，Set 會炸。
	m.Instructions = base.Instructions
	if m.Instructions.IsNull() {
		m.Instructions = types.ObjectNull(instructionsAttrTypes)
	}

	adapterObj, d := adapterFromConfig(got.AdapterConfig)
	diags.Append(d...)
	m.Adapter = adapterObj

	skills := extractDesiredSkills(got.AdapterConfig)
	desired, d := reconcileDesiredSkills(ctx, base.DesiredSkills, skills)
	diags.Append(d...)
	m.DesiredSkills = desired

	return m, diags
}

// optionalString maps an omitempty API string to null (when empty) or a value.
func optionalString(s string) types.String {
	if s == "" {
		return types.StringNull()
	}
	return types.StringValue(s)
}

// adapterFromConfig rebuilds the nested `adapter` object from adapterConfig,
// surfacing ONLY the four managed keys. If none are present the object is null
// (matching a config with no adapter block).
func adapterFromConfig(ac map[string]any) (types.Object, diag.Diagnostics) {
	var diags diag.Diagnostics
	nullObj := types.ObjectNull(adapterAttrTypes)
	if ac == nil {
		return nullObj, diags
	}
	model, hasModel := ac["model"].(string)
	engine, hasEngine := ac["engine"].(string)
	chrome, hasChrome := ac["chrome"].(bool)
	rawEnv, hasEnv := ac["env"].(map[string]any)
	if !hasModel && !hasEngine && !hasChrome && !hasEnv {
		return nullObj, diags
	}

	attrs := map[string]attr.Value{
		"model":  types.StringNull(),
		"engine": types.StringNull(),
		"chrome": types.BoolNull(),
		"env":    types.MapNull(types.ObjectType{AttrTypes: envSecretRefAttrTypes}),
	}
	if hasModel {
		attrs["model"] = types.StringValue(model)
	}
	if hasEngine {
		attrs["engine"] = types.StringValue(engine)
	}
	if hasChrome {
		attrs["chrome"] = types.BoolValue(chrome)
	}
	if hasEnv {
		envAttrs := map[string]attr.Value{}
		for name, v := range rawEnv {
			ref, _ := v.(map[string]any)
			// live 有兩種形狀：secret_ref（帶 secretId）與 plain（帶 value）。
			// 依 type 分流，另一欄留 null —— 讓 config 端的互斥語意能對稱讀回。
			envAttr := map[string]attr.Value{
				"secret_id": types.StringNull(),
				"value":     types.StringNull(),
			}
			if ref["type"] == "plain" {
				s, _ := ref["value"].(string)
				envAttr["value"] = types.StringValue(s)
			} else {
				secretID, _ := ref["secretId"].(string)
				envAttr["secret_id"] = types.StringValue(secretID)
			}
			obj, d := types.ObjectValue(envSecretRefAttrTypes, envAttr)
			diags.Append(d...)
			envAttrs[name] = obj
		}
		envMap, d := types.MapValue(types.ObjectType{AttrTypes: envSecretRefAttrTypes}, envAttrs)
		diags.Append(d...)
		attrs["env"] = envMap
	}

	obj, d := types.ObjectValue(adapterAttrTypes, attrs)
	diags.Append(d...)
	return obj, diags
}

// extractDesiredSkills pulls adapterConfig.paperclipSkillSync.desiredSkills.
func extractDesiredSkills(ac map[string]any) []string {
	if ac == nil {
		return nil
	}
	sync, ok := ac["paperclipSkillSync"].(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := sync["desiredSkills"].([]any)
	if !ok {
		return nil
	}
	skills := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			skills = append(skills, s)
		}
	}
	return skills
}

// reconcileDesiredSkills maps the server's skills onto state so drift is
// detectable without churning a phantom diff. It is the twin of reconcileGoalIds
// and runs ONLY on Read/Import (Create/Update set state=plan directly), so there
// is no create/apply convergence to break here. When the server reports NO
// skills, `base` disambiguates two cases:
//
//   - base null/unknown → return base. A null base means desired_skills is absent
//     (unmanaged here) or this is an import read; reflecting the server's [] would
//     oscillate against that null into a phantom null↔[] diff.
//   - base is a populated known list → return an EMPTY list. state had skills but
//     the server now has none: a full out-of-band clear. Returning base would hide
//     it; reflecting [] surfaces the drift so the next plan re-syncs the skills.
//
// A base that is an EMPTY known list (explicit `desired_skills = []`) lands in the
// empty-list branch, which matches it exactly (no churn).
func reconcileDesiredSkills(ctx context.Context, base types.List, serverSkills []string) (types.List, diag.Diagnostics) {
	if len(serverSkills) == 0 {
		if base.IsNull() || base.IsUnknown() {
			return base, nil
		}
		return types.ListValueFrom(ctx, types.StringType, []string{})
	}
	return types.ListValueFrom(ctx, types.StringType, serverSkills)
}

var (
	_ resource.Resource                = &agentResource{}
	_ resource.ResourceWithConfigure   = &agentResource{}
	_ resource.ResourceWithImportState = &agentResource{}
)
