// internal/provider/secret_resource.go
// paperclip_company_secret resource: declarative CRUD + import over the
// /api/companies/{cid}/secrets + /api/secrets/{id}(+/rotate) endpoints.
package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/tim80411/terraform-provider-paperclip/internal/client"
)

// paperclipManagedMode is the only managedMode this resource ever writes.
// live 探測（context pack §欄位參考）：正確值是 "paperclip_managed"，不是 spec 草稿猜的 "inline"。
const paperclipManagedMode = "paperclip_managed"

type secretResource struct {
	client *client.Client
}

func NewSecretResource() resource.Resource { return &secretResource{} }

type secretResourceModel struct {
	ID           types.String `tfsdk:"id"`
	CompanyID    types.String `tfsdk:"company_id"`
	Name         types.String `tfsdk:"name"`
	Key          types.String `tfsdk:"key"`
	Value        types.String `tfsdk:"value"`
	ValueVersion types.String `tfsdk:"value_version"`
}

func (r *secretResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_company_secret"
}

func (r *secretResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"company_id": schema.StringAttribute{
				Required:      true,
				Description:   "父 company 的 id。secret 不能跨 company 搬動，改這個欄位會整個重建。",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"name": schema.StringAttribute{Required: true},
			"key": schema.StringAttribute{
				Required: true,
				Description: "secret 的識別 key。live 探測：paperclip 會把 key 正規化成小寫" +
					`（例如 "GH_TOKEN" 存回 "gh_token"）。本 provider 在 state 保留你 config 寫的` +
					"原始大小寫，避免每次 plan 都因為這個正規化顯示假 diff。匯入（terraform import）情境" +
					"例外：import 沒有 prior state 可比對大小寫，一律直接採用 API 回傳的（已小寫化）值——" +
					`匯入一個 config 用大寫 key（如 "GH_TOKEN"）宣告的既有 secret，state 會落地成小寫的` +
					`"gh_token"，跟 config 大小寫不同；之後每次 plan 都要把 config 改成小寫，或接受這個` +
					"已知落差。",
			},
			// WriteOnly：值只存在於 config，**永遠不進 terraform.tfstate 也不進 tfplan**。
			//
			// 為什麼非這樣不可：先前是靠 module 的 `ignore_changes = [value]` 撐著——
			// plan 用 prior state（null）而非 config 值，所以 state 乾淨。但那道防線只在
			// update 路徑有效：**從零 create 會把 config 的值寫進 state**，而重建正是走 create。
			// 任何「讓真值流過 apply」的設計（SOPS / 外部 store）都必須拆掉 ignore_changes，
			// 拆掉之後沒有 WriteOnly 就會從「存 null」變成「存一顆活的 PAT」——比原本更糟。
			//
			// 框架約束（v1.19.0 `internal/fwserver/attribute_validation.go:73,82` 實證）：
			// WriteOnly 不可與 Computed 並存、Required/Optional 必須恰好一個。
			// **與 Sensitive 可以並存**——框架沒有任何檢查禁止（卡上列為「未查證」，現已查證）。
			// 需要 Terraform 1.11+；本機 v1.15.8 滿足。
			//
			// 值一律從 `req.Config` 讀，不能從 `req.Plan`——write-only 在 plan 裡永遠是 null。
			// 框架另外會在 Create/Update 之後自動把 state 裡的 write-only 欄位抹成 null
			// （`server_createresource.go:214` 的 NullifyWriteOnlyAttributes），
			// 所以就算 provider 寫錯也不會外洩；我們仍明確設 null，讓意圖寫在程式碼裡。
			"value": schema.StringAttribute{
				Required:  true,
				WriteOnly: true,
				Sensitive: true,
				Description: "secret 明文值（write-only：不進 state、不進 plan）。" +
					"live 探測：API 完全不會回傳它（連 hasValue 欄位都沒有）。" +
					"單獨改這個欄位不會觸發 rotate；要送新值到 paperclip，必須同時 bump value_version。" +
					"典型用法是配 `variable { ephemeral = true }`，值由 wrapper 經 TF_VAR_ 餵入。",
			},
			"value_version": schema.StringAttribute{
				Optional: true,
				Description: "改這個值來觸發 rotate（呼叫 POST /api/secrets/{id}/rotate，" +
					"送出目前 config 的 value）。只改 value 不 bump 這個欄位，state 會更新但不會打 rotate。",
			},
		},
	}
}

// ModifyPlan is where the "value changed but value_version didn't" guard MUST
// live — not in Update.
//
// 2026-07-29 實測（scratch company，本 provider 的 spike）：把 write-only 的
// `value` 換成一個完全不同的字串，`terraform plan` 回的是
// **「No changes. Your infrastructure matches the configuration.」exit 0**。
// Terraform 根本不比較 write-only 值，所以不會產生 diff、不會呼叫 Update ——
// 放在 Update 裡的守衛是永遠不會執行的死碼。
//
// 這條性質本身是安全的（沒有假的 state 更新），但很不透明：把 SOPS 裡的 token
// 換掉卻忘記 bump `value_version`，apply 是個徹底的 no-op 而且**一句話都不說**，
// 你會以為 rotate 過了。在 plan 階段當場報錯，是唯一能讓人在做決定的時候看到它的地方。
func (r *secretResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	// create（沒有 prior state）與 destroy（沒有 plan）都不在守備範圍。
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}

	var config, plan, state secretResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// 值還沒定案（引用了某個 known-after-apply 的東西）→ plan 階段無從比對，放行。
	if config.Value.IsNull() || config.Value.IsUnknown() {
		return
	}

	// 空字串在 plan 就擋（AC#4）。這一條必須排在雜湊比對之前：空字串當然跟舊雜湊不同，
	// 若讓它落到下面的分支，使用者會收到「忘記 bump value_version」這種誤導性訊息，
	// 照著做（bump 一下）反而會把 live 的 secret 覆寫成空。
	if config.Value.ValueString() == "" {
		resp.Diagnostics.AddError(
			"secret value is empty",
			"`value` resolved to an empty string. Applying it would overwrite the live secret with "+
				"nothing, and agents would then fail authentication in confusing ways instead of the "+
				"apply failing. If the value comes from an ephemeral variable, check that the wrapper "+
				"supplying TF_VAR_… actually decrypted it.",
		)
		return
	}

	changed, known := secretValueChanged(ctx, req.Private, config.Value.ValueString(), &resp.Diagnostics)
	if resp.Diagnostics.HasError() || !known || !changed {
		return
	}
	if plan.ValueVersion.Equal(state.ValueVersion) {
		resp.Diagnostics.AddError(
			"secret value changed but value_version was not bumped",
			"The configured `value` differs from what this resource last wrote (compared via a sha256 "+
				"kept in private state — the value itself is never stored anywhere). Terraform cannot "+
				"see write-only values, so without a `value_version` bump this apply would be a SILENT "+
				"no-op: the live secret would keep its old value and nothing would tell you. "+
				"Bump `value_version` to any new value in the same change to actually rotate it.",
		)
	}
}

func (r *secretResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *secretResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan, config secretResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	// write-only 的值只在 config 裡；req.Plan 讀出來永遠是 null。
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	value, ok := secretValueFromConfig(config, &resp.Diagnostics)
	if !ok {
		return
	}

	in := client.SecretCreateInput{
		Name:        plan.Name.ValueString(),
		Key:         plan.Key.ValueString(),
		Value:       value,
		ManagedMode: paperclipManagedMode,
	}
	got, err := r.client.CreateSecret(ctx, plan.CompanyID.ValueString(), in)
	if err != nil {
		resp.Diagnostics.AddError("Create secret failed", err.Error())
		return
	}

	resp.Diagnostics.Append(setSecretValueHash(ctx, resp.Private, value)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, secretFromAPI(got, plan))...)
}

func (r *secretResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state secretResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	got, err := r.client.GetSecret(ctx, state.CompanyID.ValueString(), state.ID.ValueString())
	if err != nil {
		if client.IsGone(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Read secret failed", err.Error())
		return
	}
	model := secretFromAPI(got, state)
	model.Key = reconcileKey(state.Key, got.Key)
	resp.Diagnostics.Append(resp.State.Set(ctx, model)...)
}

func (r *secretResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state, config secretResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	value, ok := secretValueFromConfig(config, &resp.Diagnostics)
	if !ok {
		return
	}

	// 擋掉「改了 value 卻沒 bump value_version」——這個組合如果放行，Update 會讓 state
	// 看起來已經更新，但完全不打 rotate，live 上的 secret 仍是舊值，且之後也不會再有
	// 任何 plan diff 讓人發現漏了 rotate。寧可當場報錯。
	//
	// ⚠️ 改成 WriteOnly 之後，原本「比對 plan.Value 與 state.Value」的做法失效了：
	// 兩邊現在都永遠是 null。改用 private state 存 sha256——這是官方對 write-only
	// 欄位建議的 companion pattern。private state 不會出現在 `terraform show`，
	// 存的又只是雜湊，所以既擋得住 footgun 也不洩漏值本身。
	changed, known := secretValueChanged(ctx, req.Private, value, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if known && changed && plan.ValueVersion.Equal(state.ValueVersion) {
		resp.Diagnostics.AddError(
			"value changed but value_version was not bumped",
			"`value` differs from the value this resource last wrote (compared via a sha256 kept in "+
				"private state — the value itself is never stored) but `value_version` did not change, "+
				"so this secret would silently keep its old value live while state moved on as if it "+
				"rotated. Bump `value_version` (to any new value) in the same change to actually rotate it.",
		)
		return
	}

	// 只送有變的欄位（指標）→ 保留未管欄位（spec §6.3）。
	in := buildSecretUpdateInput(plan, state)
	var got *client.Secret
	var err error
	if in.Name != nil || in.Key != nil {
		got, err = r.client.UpdateSecret(ctx, state.ID.ValueString(), in)
		if err != nil {
			resp.Diagnostics.AddError("Update secret failed", err.Error())
			return
		}
	}

	// rotate 只在 value_version 改變時才打——單獨改 value 不會觸發（brief 明訂，也是
	// spec §6.2 write-only secret 的標準手法：value 讀不回來，version 才是漂移偵測的錨點）。
	if shouldRotateSecret(plan, state) {
		got, err = r.client.RotateSecret(ctx, state.ID.ValueString(), value)
		if err != nil {
			resp.Diagnostics.AddError("Rotate secret failed", err.Error())
			return
		}
	}

	// 每次 Update 都把雜湊寫回去，包含「什麼都沒變」的那條路徑：
	// 匯入或舊 state 升級上來的 resource 一開始沒有雜湊，這裡補上，
	// 下一次才有東西可比。
	resp.Diagnostics.Append(setSecretValueHash(ctx, resp.Private, value)...)

	if got == nil {
		// name/key/value_version 都沒變（上面的 guard 已經擋掉「只改 value」的情況，
		// 所以真的走到這裡代表整個 model 跟 state 一致）——不需要打 PATCH 或 rotate，
		// id/name 這些欄位也早就跟 state 一樣，不必為了組 state 多打一次 GetSecret。
		resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, secretFromAPI(got, plan))...)
}

func (r *secretResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state secretResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.DeleteSecret(ctx, state.ID.ValueString()); err != nil && !client.IsGone(err) {
		resp.Diagnostics.AddError("Delete secret failed", err.Error())
	}
}

// ImportState 用複合 ID "<company_id>/<secret_id>"：live 探測沒有 GET /api/secrets/{id}
// 單筆端點（回 404 "API route not found"），GetSecret 得靠 list-under-company 實作，
// 因此光有 secret id 不夠，import 時必須一起帶 company_id。
func (r *secretResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts := strings.SplitN(req.ID, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		resp.Diagnostics.AddError(
			"Unexpected Import Identifier",
			fmt.Sprintf(`Expected import ID in the form "company_id/secret_id", got: %q`, req.ID),
		)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("company_id"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), parts[1])...)
}

// buildSecretUpdateInput returns an update input containing ONLY the fields
// that changed between state and plan (spec §6.3). value/value_version never
// appear here — they are rotate's job, never PATCH's (§6.2).
func buildSecretUpdateInput(plan, state secretResourceModel) client.SecretUpdateInput {
	var in client.SecretUpdateInput
	if !plan.Name.Equal(state.Name) {
		v := plan.Name.ValueString()
		in.Name = &v
	}
	if !plan.Key.Equal(state.Key) {
		v := plan.Key.ValueString()
		in.Key = &v
	}
	return in
}

// shouldRotateSecret reports whether value_version changed between state and
// plan — the sole trigger for POST /api/secrets/{id}/rotate. A bare change to
// `value` without bumping `value_version` is intentionally NOT a trigger.
func shouldRotateSecret(plan, state secretResourceModel) bool {
	return !plan.ValueVersion.Equal(state.ValueVersion)
}

// secretValueHashKey is the private-state key holding sha256(value). Private
// state never appears in `terraform show`/`terraform output`, and a hash is not
// reversible — so this restores the "did the value change?" signal that went
// away with WriteOnly, without putting the secret anywhere.
const secretValueHashKey = "value_sha256"

// private state 的值必須是合法 JSON（框架會驗），所以包成物件而不是裸字串。
type secretValueHashPayload struct {
	SHA256 string `json:"sha256"`
}

func hashSecretValue(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

// secretValueFromConfig pulls the write-only value out of the CONFIG (never the
// plan — write-only is always null there) and enforces AC#4: an empty value must
// never reach the API.
//
// 為什麼空字串要當成錯誤而不是「沒設」：`value` 是 Required，所以漏設會在 plan 就被擋；
// 真正危險的是 `value = var.something` 而那個變數解出空字串——那會靜靜地把 live 的
// secret 覆寫成空，agent 拿到一個空的 token，症狀是「認證莫名其妙失敗」而不是「apply 失敗」。
func secretValueFromConfig(config secretResourceModel, diags *diag.Diagnostics) (string, bool) {
	if config.Value.IsNull() || config.Value.IsUnknown() {
		diags.AddError(
			"secret value is not available",
			"`value` is write-only and must be readable from configuration at apply time, but it "+
				"resolved to null/unknown. If it comes from an ephemeral variable, make sure the "+
				"wrapper that supplies TF_VAR_… actually ran.",
		)
		return "", false
	}
	v := config.Value.ValueString()
	if v == "" {
		diags.AddError(
			"secret value is empty",
			"`value` resolved to an empty string. Sending it would overwrite the live secret with "+
				"nothing — agents would then fail authentication in confusing ways rather than the "+
				"apply failing. Refusing to write an empty secret.",
		)
		return "", false
	}
	return v, true
}

func setSecretValueHash(ctx context.Context, private privateStateSetter, value string) diag.Diagnostics {
	var diags diag.Diagnostics
	if private == nil {
		return diags
	}
	payload, err := json.Marshal(secretValueHashPayload{SHA256: hashSecretValue(value)})
	if err != nil {
		diags.AddError("Encoding secret value hash failed", err.Error())
		return diags
	}
	diags.Append(private.SetKey(ctx, secretValueHashKey, payload)...)
	return diags
}

// secretValueChanged compares the config value against the hash this resource
// last wrote. `known` is false when there is no prior hash — an imported
// resource, or state written before write-only landed. In that case the caller
// must NOT error: it has nothing to compare against, and failing would make
// every import unusable. Update() writes the hash on its way out, so the very
// next apply has a baseline.
func secretValueChanged(ctx context.Context, private privateStateGetter, value string, diags *diag.Diagnostics) (changed, known bool) {
	if private == nil {
		return false, false
	}
	raw, d := private.GetKey(ctx, secretValueHashKey)
	diags.Append(d...)
	if diags.HasError() || len(raw) == 0 {
		return false, false
	}
	var payload secretValueHashPayload
	if err := json.Unmarshal(raw, &payload); err != nil || payload.SHA256 == "" {
		// 壞掉的 private state 當成「沒有基準」處理，不要讓它擋住 apply。
		return false, false
	}
	return payload.SHA256 != hashSecretValue(value), true
}

// reconcileKey preserves the caller's own casing for `key` unless the API's
// value is a genuine (non-case) drift. live 探測：paperclip 把 key 正規化成小寫
// （"GH_TOKEN" → "gh_token"）；若逐字比對 API 回傳值會讓每次 Read 都出現假 diff，
// 所以只有大小寫以外的差異才代表 key 真的被外部改掉，這時才採用 API 的值。
func reconcileKey(prior types.String, apiKey string) types.String {
	if !prior.IsNull() && strings.EqualFold(prior.ValueString(), apiKey) {
		return prior
	}
	return types.StringValue(apiKey)
}

// secretFromAPI builds resource state from the API response, keeping the
// caller's own copy of fields the API either never returns (`value`,
// write-only) or silently normalizes (`key`'s casing — see reconcileKey).
// Create/Update always pass `plan` as base so the returned state matches
// exactly what was planned (required for non-Computed attributes); Read
// passes `state` and then applies reconcileKey on top.
func secretFromAPI(got *client.Secret, base secretResourceModel) secretResourceModel {
	base.ID = types.StringValue(got.ID)
	base.Name = types.StringValue(got.Name)
	// value 是 WriteOnly：明確設 null。框架在 Create/Update 之後也會自己抹一次
	// （NullifyWriteOnlyAttributes），但把意圖寫在這裡，讀 code 的人不必去翻框架原始碼
	// 才敢相信 state 裡不會有真值。
	base.Value = types.StringNull()
	return base
}

// privateStateGetter/Setter 讓 helper 不必依賴 framework 的內部 privatestate 型別，
// 也讓單元測試可以塞假的進去。resource.{Create,Update}{Request,Response}.Private
// 直接滿足這兩個介面。
type privateStateGetter interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
}

type privateStateSetter interface {
	SetKey(ctx context.Context, key string, value []byte) diag.Diagnostics
}

var (
	_ resource.Resource                = &secretResource{}
	_ resource.ResourceWithConfigure   = &secretResource{}
	_ resource.ResourceWithImportState = &secretResource{}
	_ resource.ResourceWithModifyPlan  = &secretResource{}
)
