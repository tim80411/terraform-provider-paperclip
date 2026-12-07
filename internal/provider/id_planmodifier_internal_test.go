// internal/provider/id_planmodifier_internal_test.go
//
// 迴歸測試：每個 Computed 屬性都必須帶 UseStateForUnknown（除了下面明列的例外）。
//
// 為什麼這條值得一支專門的測試 —— 2026-07-28 對真實實例實測踩到兩次：
//
//  1. 五個 resource 的 "id" 只寫 Computed: true。Computed 屬性少了
//     UseStateForUnknown，任何一次 in-place update 都會讓它變成
//     (known after apply)；而 budget / secret / goal / project / agent /
//     routine 的 company_id 全是 RequiresReplace ⇒ 只改
//     company.description 一個字，terraform 就規劃出
//     "7 to add, 1 to change, 7 to destroy"，真實爆炸範圍是整間公司
//     整組 resource（含 adapterType=cursor、Create 建不回來的那個 agent）。
//
//  2. routine.description 同樣缺這個 modifier，後果更糟：該欄位在慣例上是
//     刻意不宣告的（bundle routine、40+ 行 agent prompt），所以只要改該
//     routine 的 title，description 就變 unknown，build*UpdateInput 送出
//     "" ⇒ 整份 prompt 被清空。實測一份約 4KB 的 bundle 文件整份變 UNKNOWN。
//
// 兩次都是「validate 與 no-op plan 永遠測不到、只有真的規劃一次變更才會浮現」。
// 這支測試把那個不變式變成編譯期就跑得到的斷言。
package provider

import (
	"context"
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
)

// 明列的例外。加東西進這張表**必須**寫理由 —— 預設答案是「補上
// UseStateForUnknown」，不是「加進例外表」。
var computedWithoutUseStateForUnknown = map[string]string{
	// project 的 inline workspace 三兄弟。2026-07-28 對真實實例實測
	// （Onboarding 宣告 workspace = null，再改它的 description）：
	// workspace 維持 known-null，**沒有**變 unknown、沒有觸發 replace，
	// 所以目前不可利用。
	//
	// 之所以不順手補上：workspace 帶 RequiresReplace，補了 usfu 會改變
	// 「把 workspace 宣告整段移除」的語意 —— 現在是觸發 replace（吵但明顯），
	// 補了會變成靜默沿用 live 值（安靜但會漂移）。兩者都不理想，
	// 而既然實測不可利用，就不在沒有需求時動共用 module 的行為。
	"paperclip_project.workspace":   "實測不會變 unknown；且帶 RequiresReplace，補 usfu 會改變『移除宣告』的語意",
	"paperclip_project.source_type": "workspace 巢狀物件內的 module 固定值，隨 workspace 一起處理",
	"paperclip_project.is_primary":  "同上",

	// 會自己變動的營運數字（2026-12-07）。server 每次讀取都用本月 cost_events 現算，
	// 走 API 金鑰計費的 agent 每跑一次就漲。加了 UseStateForUnknown，公司資源因別的欄位
	// update 時 plan 會把它釘成舊值，apply 讀回新值 ⇒ "inconsistent result after apply"。
	// 這裡的 unknown 不可利用：changedWholeCents 對 unknown 回 ok=false（不送 PATCH），
	// 也沒有 RequiresReplace；Update 的 IsEmpty 路徑會用 prior state 補掉 unknown。
	// 兩者由 company_resource_internal_test.go 的 TestBuildCompanyUpdateInput_SpentUnknownNotSent
	// 與 TestCompanySchema_SpentMonthlyCentsHasNoUseStateForUnknown 釘住。
	"paperclip_company.spent_monthly_cents": "server 現算、隨時變動；釘成 state 值會讓 apply 報 inconsistent result。unknown 不會被送出",
}

func TestComputedAttributesUseStateForUnknown(t *testing.T) {
	p := &paperclipProvider{}
	ctx := context.Background()

	for _, newResource := range p.Resources(ctx) {
		r := newResource()

		var metaResp resource.MetadataResponse
		r.Metadata(ctx, resource.MetadataRequest{ProviderTypeName: "paperclip"}, &metaResp)
		typeName := metaResp.TypeName

		var schemaResp resource.SchemaResponse
		r.Schema(ctx, resource.SchemaRequest{}, &schemaResp)

		for name, attr := range schemaResp.Schema.Attributes {
			if !attr.IsComputed() {
				continue
			}

			key := fmt.Sprintf("%s.%s", typeName, name)
			if _, allowed := computedWithoutUseStateForUnknown[key]; allowed {
				continue
			}

			if !hasPlanModifier(attr) {
				t.Errorf("%s：Computed 屬性沒有任何 PlanModifier。\n"+
					"  必須是 UseStateForUnknown，否則 config 省略它時，任何一次\n"+
					"  其他欄位的 in-place update 都會讓它在 plan 變成 unknown，\n"+
					"  build*UpdateInput 便送出 \"\"（或連帶觸發 RequiresReplace）。\n"+
					"  若確定不可利用，把它加進 computedWithoutUseStateForUnknown 並寫理由。", key)
			}
		}
	}
}

// hasPlanModifier 對不同型別的 attribute 取 PlanModifiers 長度。
// framework 沒有共用介面暴露這個，只能逐型別斷言。
func hasPlanModifier(attr schema.Attribute) bool {
	switch a := attr.(type) {
	case schema.StringAttribute:
		return len(a.PlanModifiers) > 0
	case schema.BoolAttribute:
		return len(a.PlanModifiers) > 0
	case schema.Int64Attribute:
		return len(a.PlanModifiers) > 0
	case schema.Float64Attribute:
		return len(a.PlanModifiers) > 0
	case schema.NumberAttribute:
		return len(a.PlanModifiers) > 0
	case schema.ListAttribute:
		return len(a.PlanModifiers) > 0
	case schema.SetAttribute:
		return len(a.PlanModifiers) > 0
	case schema.MapAttribute:
		return len(a.PlanModifiers) > 0
	case schema.ObjectAttribute:
		return len(a.PlanModifiers) > 0
	case schema.SingleNestedAttribute:
		return len(a.PlanModifiers) > 0
	case schema.ListNestedAttribute:
		return len(a.PlanModifiers) > 0
	case schema.SetNestedAttribute:
		return len(a.PlanModifiers) > 0
	case schema.MapNestedAttribute:
		return len(a.PlanModifiers) > 0
	default:
		// 未知型別：保守地當成「沒有」，逼人來這裡補一個 case。
		return false
	}
}

// "id" 是最關鍵的一個（它的 unknown 會連帶 replace 所有子 resource），
// 所以除了上面的通則，再單獨釘一次：它必須存在、Computed、且有 PlanModifier。
func TestAllResourceIDsUseStateForUnknown(t *testing.T) {
	p := &paperclipProvider{}
	ctx := context.Background()

	for _, newResource := range p.Resources(ctx) {
		r := newResource()

		var metaResp resource.MetadataResponse
		r.Metadata(ctx, resource.MetadataRequest{ProviderTypeName: "paperclip"}, &metaResp)
		name := metaResp.TypeName

		var schemaResp resource.SchemaResponse
		r.Schema(ctx, resource.SchemaRequest{}, &schemaResp)

		attr, ok := schemaResp.Schema.Attributes["id"]
		if !ok {
			t.Errorf("%s: 沒有 \"id\" 屬性", name)
			continue
		}
		if !attr.IsComputed() {
			t.Errorf("%s: \"id\" 應該是 Computed", name)
		}
		if !hasPlanModifier(attr) {
			t.Errorf("%s: \"id\" 沒有 PlanModifier —— 必須有 UseStateForUnknown，"+
				"否則任何一次 in-place update 都會讓 id 變 unknown，"+
				"連帶把所有 company_id=RequiresReplace 的子 resource 全部 replace", name)
		}
	}
}
