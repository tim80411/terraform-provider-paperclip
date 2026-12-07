// internal/provider/company_resource_internal_test.go
package provider

import (
	"context"
	"math/big"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/tim80411/terraform-provider-paperclip/internal/client"
)

func TestBuildCompanyUpdateInput_NothingChanged(t *testing.T) {
	state := companyResourceModel{
		ID:          types.StringValue("c1"),
		Name:        types.StringValue("Acme"),
		Description: types.StringValue("d1"),
	}
	plan := state

	in := buildCompanyUpdateInput(plan, state)

	if in.Name != nil {
		t.Errorf("Name = %v, want nil", *in.Name)
	}
	if in.Description != nil {
		t.Errorf("Description = %v, want nil", *in.Description)
	}
}

func TestBuildCompanyUpdateInput_OnlyNameChanged(t *testing.T) {
	state := companyResourceModel{
		ID:          types.StringValue("c1"),
		Name:        types.StringValue("Acme"),
		Description: types.StringValue("d1"),
	}
	plan := state
	plan.Name = types.StringValue("new")

	in := buildCompanyUpdateInput(plan, state)

	if in.Name == nil || *in.Name != "new" {
		t.Fatalf("Name = %v, want pointer to \"new\"", in.Name)
	}
	if in.Description != nil {
		t.Errorf("Description = %v, want nil", *in.Description)
	}
}

func TestBuildCompanyUpdateInput_OnlyDescriptionChanged(t *testing.T) {
	state := companyResourceModel{
		ID:          types.StringValue("c1"),
		Name:        types.StringValue("Acme"),
		Description: types.StringValue("d1"),
	}
	plan := state
	plan.Description = types.StringValue("d2")

	in := buildCompanyUpdateInput(plan, state)

	if in.Description == nil || *in.Description != "d2" {
		t.Fatalf("Description = %v, want pointer to \"d2\"", in.Description)
	}
	if in.Name != nil {
		t.Errorf("Name = %v, want nil", *in.Name)
	}
}

// ---- spent_monthly_cents（2026-12-07：server 讀回變成小數、且隨時在變）----

// 讀回的小數要原樣進 state，不能被四捨五入。
func TestCompanyFromAPI_KeepsFractionalSpend(t *testing.T) {
	m := companyFromAPI(&client.Company{ID: "c1", Name: "Acme", SpentMonthlyCents: 34.91987})
	if got := m.SpentMonthlyCents.ValueFloat64(); got != 34.91987 {
		t.Errorf("SpentMonthlyCents = %v, want 34.91987", got)
	}
}

// 資源有變更時這欄的 plan 是 unknown（沒有 UseStateForUnknown）。unknown 絕不能被當成
// 「有變更」送出——否則會把 ValueFloat64() 的 0 PATCH 上去，等於把計量表歸零。
func TestBuildCompanyUpdateInput_SpentUnknownNotSent(t *testing.T) {
	state := companyResourceModel{
		ID:                types.StringValue("c1"),
		Name:              types.StringValue("Acme"),
		SpentMonthlyCents: types.Float64Value(34.91987),
	}
	plan := state
	plan.SpentMonthlyCents = types.Float64Unknown()

	in := buildCompanyUpdateInput(plan, state)

	if in.SpentMonthlyCents != nil {
		t.Errorf("SpentMonthlyCents = %v, want nil (unknown 不可送出)", *in.SpentMonthlyCents)
	}
	if !in.IsEmpty() {
		t.Errorf("IsEmpty = false, want true（只有 unknown 的 spent 不該產生 PATCH）: %+v", in)
	}
}

// 沒宣告（null）或沒變就不送；宣告了且和 state 不同才送，而且送的是整數。
func TestBuildCompanyUpdateInput_SpentDeclared(t *testing.T) {
	base := companyResourceModel{
		ID:                types.StringValue("c1"),
		Name:              types.StringValue("Acme"),
		SpentMonthlyCents: types.Float64Value(34.91987),
	}

	t.Run("null 不送", func(t *testing.T) {
		plan := base
		plan.SpentMonthlyCents = types.Float64Null()
		if in := buildCompanyUpdateInput(plan, base); in.SpentMonthlyCents != nil {
			t.Errorf("SpentMonthlyCents = %v, want nil", *in.SpentMonthlyCents)
		}
	})
	t.Run("沒變不送", func(t *testing.T) {
		if in := buildCompanyUpdateInput(base, base); in.SpentMonthlyCents != nil {
			t.Errorf("SpentMonthlyCents = %v, want nil", *in.SpentMonthlyCents)
		}
	})
	t.Run("宣告 0 → 送整數 0", func(t *testing.T) {
		plan := base
		plan.SpentMonthlyCents = types.Float64Value(0)
		in := buildCompanyUpdateInput(plan, base)
		if in.SpentMonthlyCents == nil || *in.SpentMonthlyCents != 0 {
			t.Fatalf("SpentMonthlyCents = %v, want pointer to 0", in.SpentMonthlyCents)
		}
	})
	t.Run("宣告 1200 → 送整數 1200", func(t *testing.T) {
		plan := base
		plan.SpentMonthlyCents = types.Float64Value(1200)
		in := buildCompanyUpdateInput(plan, base)
		if in.SpentMonthlyCents == nil || *in.SpentMonthlyCents != 1200 {
			t.Fatalf("SpentMonthlyCents = %v, want pointer to 1200", in.SpentMonthlyCents)
		}
	})
	t.Run("漏網的小數不截斷、不送", func(t *testing.T) {
		plan := base
		plan.SpentMonthlyCents = types.Float64Value(12.5)
		if in := buildCompanyUpdateInput(plan, base); in.SpentMonthlyCents != nil {
			t.Errorf("SpentMonthlyCents = %v, want nil", *in.SpentMonthlyCents)
		}
	})
}

// server 的 PATCH 驗 z.number().int()：小數要在 plan 階段就被擋下。
func TestFloat64WholeNumber(t *testing.T) {
	cases := []struct {
		name    string
		value   types.Float64
		wantErr bool
	}{
		{"null", types.Float64Null(), false},
		{"unknown", types.Float64Unknown(), false},
		{"0", types.Float64Value(0), false},
		{"1200", types.Float64Value(1200), false},
		{"12.5", types.Float64Value(12.5), true},
		{"34.91987", types.Float64Value(34.91987), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var resp validator.Float64Response
			float64WholeNumber{}.ValidateFloat64(context.Background(), validator.Float64Request{
				Path:        path.Root("spent_monthly_cents"),
				ConfigValue: tc.value,
			}, &resp)
			if got := resp.Diagnostics.HasError(); got != tc.wantErr {
				t.Errorf("HasError = %v, want %v (%v)", got, tc.wantErr, resp.Diagnostics)
			}
		})
	}
}

func companySchema(t *testing.T) schema.Schema {
	t.Helper()
	var resp resource.SchemaResponse
	(&companyResource{}).Schema(context.Background(), resource.SchemaRequest{}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Schema: %v", resp.Diagnostics)
	}
	return resp.Schema
}

// 釘住設計：Float64、Optional+Computed、**沒有** plan modifier（見 schema 註解）。
// 有人「順手」把 UseStateForUnknown 補回來，這支會先爆。
func TestCompanySchema_SpentMonthlyCentsHasNoUseStateForUnknown(t *testing.T) {
	attr, ok := companySchema(t).Attributes["spent_monthly_cents"]
	if !ok {
		t.Fatal("spent_monthly_cents 不在 schema 裡")
	}
	f, ok := attr.(schema.Float64Attribute)
	if !ok {
		t.Fatalf("spent_monthly_cents 是 %T，want schema.Float64Attribute（server 讀回是 double）", attr)
	}
	if !f.Optional || !f.Computed {
		t.Errorf("Optional=%v Computed=%v, want 兩者皆 true", f.Optional, f.Computed)
	}
	if len(f.PlanModifiers) != 0 {
		t.Errorf("PlanModifiers = %d 個, want 0——釘成 state 值會讓 apply 報 inconsistent result", len(f.PlanModifiers))
	}
}

// companyRaw 依 schema 組一個完整的 tftypes 物件：overrides 以外的屬性一律 null。
func companyRaw(t *testing.T, s schema.Schema, overrides map[string]tftypes.Value) tftypes.Value {
	t.Helper()
	objType, ok := s.Type().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatalf("schema type is not an object")
	}
	vals := make(map[string]tftypes.Value, len(objType.AttributeTypes))
	for name, typ := range objType.AttributeTypes {
		if v, ok := overrides[name]; ok {
			vals[name] = v
			continue
		}
		vals[name] = tftypes.NewValue(typ, nil)
	}
	return tftypes.NewValue(objType, vals)
}

// 既有 state 是 Int64 時代寫下的整數 0。Int64 與 Float64 在協定層都是 tftypes.Number，
// 所以新 schema 要能直接讀它（不需要 state upgrader）。小數值也一併確認。
func TestCompanyState_LegacyIntegerSpentDecodes(t *testing.T) {
	s := companySchema(t)
	for _, tc := range []struct {
		name string
		raw  *big.Float
		want float64
	}{
		{"legacy int 0", new(big.Float).SetInt64(0), 0},
		{"fractional", big.NewFloat(34.91987), 34.91987},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := tfsdk.State{Schema: s, Raw: companyRaw(t, s, map[string]tftypes.Value{
				"id":                  tftypes.NewValue(tftypes.String, "c1"),
				"name":                tftypes.NewValue(tftypes.String, "Acme"),
				"spent_monthly_cents": tftypes.NewValue(tftypes.Number, tc.raw),
			})}
			var m companyResourceModel
			if diags := st.Get(context.Background(), &m); diags.HasError() {
				t.Fatalf("State.Get: %v", diags)
			}
			if got := m.SpentMonthlyCents.ValueFloat64(); got != tc.want {
				t.Errorf("SpentMonthlyCents = %v, want %v", got, tc.want)
			}
		})
	}
}

// Update 沒有要送的欄位時走 IsEmpty 捷徑、直接把 plan 寫成 state。plan 裡 spent 是
// unknown 時，寫進 state 的必須是已知值（framework 不允許 apply 後留 unknown）。
// 這條路徑不打 API，所以 client 是 nil 也該跑得完。
func TestCompanyUpdate_EmptyPatchResolvesUnknownSpend(t *testing.T) {
	ctx := context.Background()
	s := companySchema(t)
	common := map[string]tftypes.Value{
		"id":   tftypes.NewValue(tftypes.String, "c1"),
		"name": tftypes.NewValue(tftypes.String, "Acme"),
	}
	with := func(spent tftypes.Value) map[string]tftypes.Value {
		m := map[string]tftypes.Value{"spent_monthly_cents": spent}
		for k, v := range common {
			m[k] = v
		}
		return m
	}
	stateRaw := companyRaw(t, s, with(tftypes.NewValue(tftypes.Number, big.NewFloat(34.91987))))
	planRaw := companyRaw(t, s, with(tftypes.NewValue(tftypes.Number, tftypes.UnknownValue)))

	req := resource.UpdateRequest{
		Plan:  tfsdk.Plan{Schema: s, Raw: planRaw},
		State: tfsdk.State{Schema: s, Raw: stateRaw},
	}
	resp := resource.UpdateResponse{State: tfsdk.State{Schema: s, Raw: planRaw}}
	(&companyResource{}).Update(ctx, req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Update: %v", resp.Diagnostics)
	}
	if !resp.State.Raw.IsFullyKnown() {
		t.Fatalf("state 留有 unknown：%v", resp.State.Raw)
	}
	var got companyResourceModel
	if diags := resp.State.Get(ctx, &got); diags.HasError() {
		t.Fatalf("State.Get: %v", diags)
	}
	if v := got.SpentMonthlyCents.ValueFloat64(); v != 34.91987 {
		t.Errorf("SpentMonthlyCents = %v, want 34.91987（prior state）", v)
	}
}
