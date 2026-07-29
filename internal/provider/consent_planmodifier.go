// internal/provider/consent_planmodifier.go
package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// consentDerived is UseStateForUnknown with one escape hatch: when
// `feedback_data_sharing_enabled` changes, the attribute is left UNKNOWN so the
// server can derive a new value.
//
// 為什麼需要它（2026-07-29 acceptance 實測抓到）：feedbackDataSharingConsentAt /
// ConsentByUserId / TermsVersion 這三個欄位是 **server 從 enabled 推導出來的**——
// 把 enabled 從 false 改成 true，server 會自動寫入當下時間、操作者 id、條款版本。
//
// 純 UseStateForUnknown 會把 plan 值釘在舊的 null，apply 後 server 回傳真值 ⇒
//
//	Error: Provider produced inconsistent result after apply
//	.feedback_data_sharing_consent_at: was null, but now "2026-07-29T03:58:59.728Z"
//
// 反過來，完全不用 plan modifier 也不行：那樣任何一次無關的 update（改個 name）
// 都會讓三個欄位變成 (known after apply)，plan 輸出被雜訊淹沒。
//
// 這個 modifier 精確表達真正的依賴：只有 enabled 動了才重算。
type consentDerived struct{}

func (consentDerived) Description(_ context.Context) string {
	return "Keeps the prior value unless feedback_data_sharing_enabled changes, in which case the server re-derives it."
}

func (m consentDerived) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (consentDerived) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	// create：沒有 prior state，維持 unknown 讓 server 決定。
	if req.State.Raw.IsNull() {
		return
	}
	// destroy：沒有 plan。
	if req.Plan.Raw.IsNull() {
		return
	}
	// config 明確給了值 → 尊重它，不介入。
	if !req.PlanValue.IsUnknown() {
		return
	}

	var planEnabled, stateEnabled types.Bool
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("feedback_data_sharing_enabled"), &planEnabled)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("feedback_data_sharing_enabled"), &stateEnabled)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !planEnabled.Equal(stateEnabled) {
		return // 讓它保持 unknown：server 會重新推導
	}
	resp.PlanValue = req.StateValue
}

var _ planmodifier.String = consentDerived{}
