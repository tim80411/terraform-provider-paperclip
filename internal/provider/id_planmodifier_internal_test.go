// internal/provider/id_planmodifier_internal_test.go
//
// 迴歸測試：每個 resource 的 "id" 都必須帶 UseStateForUnknown。
//
// 為什麼這條值得一支專門的測試 —— 2026-07-28 對 live Zhiri 實測踩到的事故：
// company / secret / agent / goal / project 的 "id" 當初只寫 Computed: true。
// Computed 屬性少了 UseStateForUnknown，任何一次 in-place update 都會讓它變成
// (known after apply)；而 budget / secret / goal / project / agent / routine 的
// company_id 全都是 RequiresReplace ⇒ 只改 company.description 一個字，
// terraform 就規劃出 "7 to add, 1 to change, 7 to destroy"，
// 而且 routine 被 replace 會連帶 trigger、project 連帶 workspace，
// 真實爆炸範圍是整間公司 21 個 resource。
//
// 當時只因為 module 對 company/secret/agent/project 寫死了 prevent_destroy，
// plan 才以 "Instance cannot be destroyed" 中止 —— prevent_destroy 是絆索，
// 不是安全網：它把災難變成錯誤，並不能讓 plan 正確。
//
// 這支測試遍歷 provider 註冊的所有 resource，所以將來新增 resource 時
// 忘記加 UseStateForUnknown 會在這裡當掉，而不是在某間營運中的公司上。
package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
)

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

		strAttr, ok := attr.(schema.StringAttribute)
		if !ok {
			t.Errorf("%s: \"id\" 不是 StringAttribute (%T)", name, attr)
			continue
		}

		if !strAttr.Computed {
			t.Errorf("%s: \"id\" 應該是 Computed", name)
		}

		if len(strAttr.PlanModifiers) == 0 {
			t.Errorf("%s: \"id\" 沒有任何 PlanModifier —— 必須有 UseStateForUnknown，"+
				"否則任何一次 in-place update 都會讓 id 變 unknown，"+
				"連帶把所有 company_id=RequiresReplace 的子 resource 全部 replace", name)
		}
	}
}
