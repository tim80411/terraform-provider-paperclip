// internal/provider/company_resource.go
// paperclip_company resource: declarative CRUD + import over the /api/companies endpoints.
package provider

import (
	"context"
	"fmt"
	"math"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/float64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/tim80411/terraform-provider-paperclip/internal/client"
)

// brandColorRE mirrors the API's own pattern (^#[0-9a-fA-F]{6}$) so a typo fails
// at plan time with a useful message instead of a 400 halfway through apply.
var brandColorRE = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

type companyResource struct {
	client *client.Client
}

func NewCompanyResource() resource.Resource { return &companyResource{} }

type companyResourceModel struct {
	ID          types.String `tfsdk:"id"`
	Name        types.String `tfsdk:"name"`
	Description types.String `tfsdk:"description"`

	AttachmentMaxBytes               types.Int64   `tfsdk:"attachment_max_bytes"`
	DefaultResponsibleUserID         types.String  `tfsdk:"default_responsible_user_id"`
	Status                           types.String  `tfsdk:"status"`
	SpentMonthlyCents                types.Float64 `tfsdk:"spent_monthly_cents"`
	RequireBoardApprovalForNewAgents types.Bool    `tfsdk:"require_board_approval_for_new_agents"`
	FeedbackDataSharingEnabled       types.Bool    `tfsdk:"feedback_data_sharing_enabled"`
	FeedbackDataSharingConsentAt     types.String  `tfsdk:"feedback_data_sharing_consent_at"`
	FeedbackDataSharingConsentByUser types.String  `tfsdk:"feedback_data_sharing_consent_by_user_id"`
	FeedbackDataSharingTermsVersion  types.String  `tfsdk:"feedback_data_sharing_terms_version"`
	BrandColor                       types.String  `tfsdk:"brand_color"`
	LogoAssetID                      types.String  `tfsdk:"logo_asset_id"`
}

func (r *companyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_company"
}

func (r *companyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Attributes: map[string]schema.Attribute{
			// UseStateForUnknown：id 是 server 指派且終生不變。少了它，任何一次 in-place
			// update 都會讓 id 變成 (known after apply)，而每個子 resource 的 company_id
			// 都是 RequiresReplace ⇒ 只改 description 就會把整間公司的內容全部 replace。
			// 2026-07-28 對真實實例實測：改一個字 → 7 to add / 7 to destroy，
			// 且因 prevent_destroy 報錯而中止（plan 只走到 8/21 個 resource）。
			"id": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{Required: true},
			// UseStateForUnknown：同 routine.description 的坑。實測的公司目前都宣告了
			// description 所以沒暴露，但只要有一間公司省略它，改 name 就會讓 description
			// 在 plan 變成 unknown ⇒ PATCH 掉 live 的公司描述。
			"description": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},

			// 以下 11 個是 PATCH /api/companies/{companyId} 支援、但先前沒被 provider
			// 暴露的欄位（budgetMonthlyCents 不在此——它歸 paperclip_company_budget 管）。
			//
			// 全部 Optional+Computed+UseStateForUnknown，不給 schema Default。理由是
			// FINDINGS §6/§7 的教訓：給了 Default，任何「live 有值但 config 沒宣告」的
			// 公司都會被拉回預設值 ⇒ 對既有的 21 個 resource 產生假 diff（AC#8 要求 plan
			// 必須為 0）。Optional+Computed 沒宣告時沿用 state，宣告了才管。
			//
			// 代價（明講）：宣告過的欄位再從 config 移除**不會**回到預設，state 會留著
			// 舊值。要真的還原得手動 PATCH 或 taint。這與 adapter_type 是同一組取捨。
			"attachment_max_bytes": schema.Int64Attribute{
				Optional:      true,
				Computed:      true,
				Description:   "單一附件上限（bytes）。live 預設 10485760（10MiB），API 上限 1073741824（1GiB）。",
				PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
				Validators:    []validator.Int64{int64validator.Between(1, 1073741824)},
			},
			"default_responsible_user_id": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Description:   "預設負責人的 user id。live 探測：同一實例的多間公司會指向同一個 board user。",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"status": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Description:   `公司狀態："active" / "paused" / "archived"。`,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Validators:    []validator.String{stringvalidator.OneOf("active", "paused", "archived")},
			},
			// Float64 而非 Int64：server 讀回是 double precision 的現算值（本月 cost_events
			// 加總），有 agent 走 API 金鑰計費就會出現小數 cents（2026-12-07 live 讀回 34.91987）。
			// Int64 與 Float64 在協定層同為 tftypes.Number ⇒ 既有 state 的 0 直接沿用，
			// 不需要 state upgrader。
			//
			// 刻意**沒有** UseStateForUnknown（例外已登記在 id_planmodifier_internal_test.go）：
			// 這個數字每跑一次計費 run 就漲。若 plan 用 UseStateForUnknown 把它釘成 state 值，
			// 公司資源因別的欄位被 update 時，plan 與 apply 之間花費一漲，apply 讀回的值
			// 就和 plan 對不上 ⇒ "Provider produced inconsistent result after apply"。
			// 不加 modifier 時：資源沒有變更 ⇒ framework 直接沿用 refresh 讀到的值（無 diff）；
			// 資源有變更 ⇒ 這欄是 (known after apply)，apply 回填 server 讀回的真值。
			// unknown 不會被當成「有變更」送出（changedWholeCents 擋掉）。
			"spent_monthly_cents": schema.Float64Attribute{
				Optional: true,
				Computed: true,
				Description: "本月（UTC）已花費（cents，可能有小數）。⚠️ 這是**營運資料不是設定**：server 每次讀取都用" +
					"本月 cost_events 現算，走 API 金鑰計費的 agent 每跑一次就會讓它增加。不宣告時只會被讀回 state，" +
					"不產生 diff；公司資源因其他欄位更新時，這欄在 plan 會顯示 (known after apply)。" +
					"宣告它會在 apply 時 PATCH 這個數字（server 只收非負整數），但 server 讀回時一律以現算值覆蓋，" +
					"所以宣告值與現算值不同時會一直有 diff，apply 也會報 inconsistent result。除非你確定要這樣做，否則別宣告。",
				Validators: []validator.Float64{float64validator.AtLeast(0), float64WholeNumber{}},
			},
			"require_board_approval_for_new_agents": schema.BoolAttribute{
				Optional:      true,
				Computed:      true,
				Description:   "新 agent 是否需要 board 核准才能啟用。",
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
			"feedback_data_sharing_enabled": schema.BoolAttribute{
				Optional:      true,
				Computed:      true,
				Description:   "是否同意分享 feedback 資料給 paperclip。",
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
			"feedback_data_sharing_consent_at": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "同意時間（RFC3339）。live 沒同意時是 null。" +
					"⚠️ 這三個 consent 欄位由 server 從 feedback_data_sharing_enabled 推導——" +
					"平常不必宣告，改 enabled 時 plan 會顯示 (known after apply)（見 consentDerived）。",
				PlanModifiers: []planmodifier.String{consentDerived{}},
			},
			"feedback_data_sharing_consent_by_user_id": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Description:   "同意者的 user id。",
				PlanModifiers: []planmodifier.String{consentDerived{}},
			},
			"feedback_data_sharing_terms_version": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Description:   "同意的條款版本。",
				PlanModifiers: []planmodifier.String{consentDerived{}},
			},
			"brand_color": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Description:   `品牌色，格式必須是 "#rrggbb"（API 用 regex 驗，非法值回 400）。`,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Validators: []validator.String{
					stringvalidator.RegexMatches(brandColorRE, `必須是 "#rrggbb" 格式的六位十六進位色碼`),
				},
			},
			"logo_asset_id": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Description:   "logo 圖檔的 asset id（uuid）。圖檔本身透過 assets/images 端點上傳，不由 TF 管。",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (r *companyResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *companyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan companyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	in := client.CompanyCreateInput{Name: plan.Name.ValueString()}
	if !plan.Description.IsNull() && !plan.Description.IsUnknown() {
		in.Description = plan.Description.ValueString()
	}
	if v, ok := int64Ptr(plan.AttachmentMaxBytes); ok {
		in.AttachmentMaxBytes = v
	}
	if v, ok := stringPtr(plan.DefaultResponsibleUserID); ok {
		in.DefaultResponsibleUserID = v
	}
	got, err := r.client.CreateCompany(ctx, in)
	if err != nil {
		resp.Diagnostics.AddError("Create company failed", err.Error())
		return
	}

	// POST 只吃 5 個欄位；其餘 9 個是 PATCH-only，所以宣告了就補一次 PATCH。
	// 用「空 state 當 prior」的 diff：只有真的被宣告的欄位會進 body。
	if follow := buildCompanyUpdateInput(plan, companyResourceModel{}); !follow.IsEmpty() {
		follow.Name, follow.Description = nil, nil // 已在 POST 送過，不重送
		follow.AttachmentMaxBytes, follow.DefaultResponsibleUserID = nil, nil
		if !follow.IsEmpty() {
			got, err = r.client.UpdateCompany(ctx, got.ID, follow)
			if err != nil {
				resp.Diagnostics.AddError("Create company failed (PATCH-only 欄位的後續設定)", err.Error())
				return
			}
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, companyFromAPI(got))...)
}

func (r *companyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state companyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	got, err := r.client.GetCompany(ctx, state.ID.ValueString())
	if err != nil {
		if client.IsGone(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Read company failed", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, companyFromAPI(got))...)
}

func (r *companyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state companyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// 只送有變的欄位（指標）→ 保留未管欄位（spec §6.3）
	in := buildCompanyUpdateInput(plan, state)
	if in.IsEmpty() {
		// 沒打 API 就直接把 plan 當結果，但 state 不能含 unknown。
		// spent_monthly_cents 沒有 UseStateForUnknown，資源有任何變更時 plan 裡它就是 unknown；
		// 這條路徑沒有 server 回應可回填，用 prior state（上次 refresh 讀到的值）補上。
		if plan.SpentMonthlyCents.IsUnknown() {
			plan.SpentMonthlyCents = state.SpentMonthlyCents
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
		return
	}
	got, err := r.client.UpdateCompany(ctx, state.ID.ValueString(), in)
	if err != nil {
		resp.Diagnostics.AddError("Update company failed", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, companyFromAPI(got))...)
}

func (r *companyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state companyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.DeleteCompany(ctx, state.ID.ValueString()); err != nil && !client.IsGone(err) {
		resp.Diagnostics.AddError("Delete company failed", err.Error())
	}
}

func (r *companyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// buildCompanyUpdateInput returns an update input containing ONLY the fields
// that changed between state and plan (spec §6.3: never send unchanged fields).
func buildCompanyUpdateInput(plan, state companyResourceModel) client.CompanyUpdateInput {
	var in client.CompanyUpdateInput
	if !plan.Name.Equal(state.Name) {
		v := plan.Name.ValueString()
		in.Name = &v
	}
	// IsUnknown 守衛：IsNull 擋不住 unknown——unknown 既非 null 也不等於 state，
	// 少了這道守衛就會把 ValueString() 的 "" 送出去，清掉 live 的描述。
	if !plan.Description.Equal(state.Description) && !plan.Description.IsNull() && !plan.Description.IsUnknown() {
		v := plan.Description.ValueString()
		in.Description = &v
	}

	// 以下 11 個共用同一組守衛：有變 + 非 null + 非 unknown 才送。
	// null/unknown 代表「沒宣告」或「這輪還沒定案」，送出去會把 live 覆寫成零值。
	if v, ok := changedInt64(plan.AttachmentMaxBytes, state.AttachmentMaxBytes); ok {
		in.AttachmentMaxBytes = v
	}
	if v, ok := changedString(plan.DefaultResponsibleUserID, state.DefaultResponsibleUserID); ok {
		in.DefaultResponsibleUserID = v
	}
	if v, ok := changedString(plan.Status, state.Status); ok {
		in.Status = v
	}
	if v, ok := changedWholeCents(plan.SpentMonthlyCents, state.SpentMonthlyCents); ok {
		in.SpentMonthlyCents = v
	}
	if v, ok := changedBool(plan.RequireBoardApprovalForNewAgents, state.RequireBoardApprovalForNewAgents); ok {
		in.RequireBoardApprovalForNewAgents = v
	}
	if v, ok := changedBool(plan.FeedbackDataSharingEnabled, state.FeedbackDataSharingEnabled); ok {
		in.FeedbackDataSharingEnabled = v
	}
	if v, ok := changedString(plan.FeedbackDataSharingConsentAt, state.FeedbackDataSharingConsentAt); ok {
		in.FeedbackDataSharingConsentAt = v
	}
	if v, ok := changedString(plan.FeedbackDataSharingConsentByUser, state.FeedbackDataSharingConsentByUser); ok {
		in.FeedbackDataSharingConsentByUser = v
	}
	if v, ok := changedString(plan.FeedbackDataSharingTermsVersion, state.FeedbackDataSharingTermsVersion); ok {
		in.FeedbackDataSharingTermsVersion = v
	}
	if v, ok := changedString(plan.BrandColor, state.BrandColor); ok {
		in.BrandColor = v
	}
	if v, ok := changedString(plan.LogoAssetID, state.LogoAssetID); ok {
		in.LogoAssetID = v
	}
	return in
}

// stringPtr / int64Ptr：把「已宣告的值」轉成可送出的指標；null/unknown 回 ok=false。
func stringPtr(v types.String) (*string, bool) {
	if v.IsNull() || v.IsUnknown() {
		return nil, false
	}
	s := v.ValueString()
	return &s, true
}

func int64Ptr(v types.Int64) (*int64, bool) {
	if v.IsNull() || v.IsUnknown() {
		return nil, false
	}
	n := v.ValueInt64()
	return &n, true
}

func boolPtr(v types.Bool) (*bool, bool) {
	if v.IsNull() || v.IsUnknown() {
		return nil, false
	}
	b := v.ValueBool()
	return &b, true
}

// changed* 是「有變才送」的三態守衛，對應 spec §6.3。
func changedString(plan, state types.String) (*string, bool) {
	if plan.Equal(state) {
		return nil, false
	}
	return stringPtr(plan)
}

func changedInt64(plan, state types.Int64) (*int64, bool) {
	if plan.Equal(state) {
		return nil, false
	}
	return int64Ptr(plan)
}

func changedBool(plan, state types.Bool) (*bool, bool) {
	if plan.Equal(state) {
		return nil, false
	}
	return boolPtr(plan)
}

// changedWholeCents 是 spent_monthly_cents 專用的 changed* 守衛：TF 端是 Float64
// （server 讀回是 double），PATCH 卻只收非負整數，所以送出前轉成 int64。
// 三態守衛照舊：沒變、null（沒宣告）、unknown（資源有變更時這欄的 plan 值）一律不送。
// 會走到轉換的值都來自 config，已由 float64WholeNumber 擋掉小數；
// 這裡再檢查一次，萬一漏網就不送，而不是靜默截斷成另一個數字。
func changedWholeCents(plan, state types.Float64) (*int64, bool) {
	if plan.Equal(state) || plan.IsNull() || plan.IsUnknown() {
		return nil, false
	}
	f := plan.ValueFloat64()
	if f != math.Trunc(f) || f < 0 || f >= math.MaxInt64 {
		return nil, false
	}
	n := int64(f)
	return &n, true
}

// float64WholeNumber 要求 config 宣告的值是整數：server 的 updateCompanySchema 對
// spentMonthlyCents 驗 z.number().int()，送 12.5 會在 apply 半途回 400。
// 讀回的值可以有小數（那是 server 現算的），只有「寫入」要整數。
type float64WholeNumber struct{}

func (float64WholeNumber) Description(_ context.Context) string {
	return "value must be a whole number (the server's PATCH only accepts integer cents)"
}

func (v float64WholeNumber) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (float64WholeNumber) ValidateFloat64(_ context.Context, req validator.Float64Request, resp *validator.Float64Response) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	f := req.ConfigValue.ValueFloat64()
	if f != math.Trunc(f) {
		resp.Diagnostics.AddAttributeError(req.Path, "spent_monthly_cents 必須是整數",
			fmt.Sprintf("宣告值 %v 有小數。server 的 PATCH 只接受非負整數 cents（z.number().int().nonnegative()）；"+
				"讀回的值可以有小數，但寫入不行。", f))
	}
}

var _ validator.Float64 = float64WholeNumber{}

// nullableString maps an API `*string` (JSON null ⇢ nil) onto TF null/value.
func nullableString(s *string) types.String {
	if s == nil {
		return types.StringNull()
	}
	return types.StringValue(*s)
}

func companyFromAPI(c *client.Company) companyResourceModel {
	return companyResourceModel{
		ID:          types.StringValue(c.ID),
		Name:        types.StringValue(c.Name),
		Description: types.StringValue(c.Description),

		AttachmentMaxBytes:               types.Int64Value(c.AttachmentMaxBytes),
		DefaultResponsibleUserID:         nullableString(c.DefaultResponsibleUserID),
		Status:                           types.StringValue(c.Status),
		SpentMonthlyCents:                types.Float64Value(c.SpentMonthlyCents),
		RequireBoardApprovalForNewAgents: types.BoolValue(c.RequireBoardApprovalForNewAgents),
		FeedbackDataSharingEnabled:       types.BoolValue(c.FeedbackDataSharingEnabled),
		FeedbackDataSharingConsentAt:     nullableString(c.FeedbackDataSharingConsentAt),
		FeedbackDataSharingConsentByUser: nullableString(c.FeedbackDataSharingConsentByUser),
		FeedbackDataSharingTermsVersion:  nullableString(c.FeedbackDataSharingTermsVersion),
		BrandColor:                       nullableString(c.BrandColor),
		LogoAssetID:                      nullableString(c.LogoAssetID),
	}
}

var (
	_ resource.Resource                = &companyResource{}
	_ resource.ResourceWithConfigure   = &companyResource{}
	_ resource.ResourceWithImportState = &companyResource{}
)
