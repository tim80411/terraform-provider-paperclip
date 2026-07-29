package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestBuildSecretUpdateInput_NothingChanged(t *testing.T) {
	state := secretResourceModel{
		ID:           types.StringValue("s1"),
		CompanyID:    types.StringValue("co1"),
		Name:         types.StringValue("gh-token"),
		Key:          types.StringValue("gh_token"),
		Value:        types.StringValue("v1"),
		ValueVersion: types.StringValue("1"),
	}
	plan := state

	in := buildSecretUpdateInput(plan, state)

	if in.Name != nil {
		t.Errorf("Name = %v, want nil", *in.Name)
	}
	if in.Key != nil {
		t.Errorf("Key = %v, want nil", *in.Key)
	}
}

func TestBuildSecretUpdateInput_OnlyNameChanged(t *testing.T) {
	state := secretResourceModel{
		ID: types.StringValue("s1"), CompanyID: types.StringValue("co1"),
		Name: types.StringValue("gh-token"), Key: types.StringValue("gh_token"),
		Value: types.StringValue("v1"), ValueVersion: types.StringValue("1"),
	}
	plan := state
	plan.Name = types.StringValue("gh-token-renamed")

	in := buildSecretUpdateInput(plan, state)

	if in.Name == nil || *in.Name != "gh-token-renamed" {
		t.Fatalf("Name = %v, want pointer to \"gh-token-renamed\"", in.Name)
	}
	if in.Key != nil {
		t.Errorf("Key = %v, want nil", *in.Key)
	}
}

func TestBuildSecretUpdateInput_OnlyKeyChanged(t *testing.T) {
	state := secretResourceModel{
		ID: types.StringValue("s1"), CompanyID: types.StringValue("co1"),
		Name: types.StringValue("gh-token"), Key: types.StringValue("gh_token"),
		Value: types.StringValue("v1"), ValueVersion: types.StringValue("1"),
	}
	plan := state
	plan.Key = types.StringValue("gh_token_2")

	in := buildSecretUpdateInput(plan, state)

	if in.Key == nil || *in.Key != "gh_token_2" {
		t.Fatalf("Key = %v, want pointer to \"gh_token_2\"", in.Key)
	}
	if in.Name != nil {
		t.Errorf("Name = %v, want nil", *in.Name)
	}
}

func TestBuildSecretUpdateInput_ValueVersionAloneNeverBuildsPatchFields(t *testing.T) {
	// value/value_version 從不透過 PATCH 送——這是 rotate 的職責，build-update-input 不該碰它們。
	state := secretResourceModel{
		ID: types.StringValue("s1"), CompanyID: types.StringValue("co1"),
		Name: types.StringValue("gh-token"), Key: types.StringValue("gh_token"),
		Value: types.StringValue("v1"), ValueVersion: types.StringValue("1"),
	}
	plan := state
	plan.Value = types.StringValue("v2")
	plan.ValueVersion = types.StringValue("2")

	in := buildSecretUpdateInput(plan, state)

	if in.Name != nil || in.Key != nil {
		t.Errorf("in = %+v, want both nil (value/value_version changes must not leak into PATCH)", in)
	}
}

func TestShouldRotateSecret(t *testing.T) {
	base := secretResourceModel{ValueVersion: types.StringValue("1")}

	same := base
	if shouldRotateSecret(same, base) {
		t.Error("shouldRotateSecret = true, want false when value_version unchanged")
	}

	bumped := base
	bumped.ValueVersion = types.StringValue("2")
	if !shouldRotateSecret(bumped, base) {
		t.Error("shouldRotateSecret = false, want true when value_version changed")
	}

	// null → null 不算變更（都沒設過 value_version）。
	nullState := secretResourceModel{}
	nullPlan := secretResourceModel{}
	if shouldRotateSecret(nullPlan, nullState) {
		t.Error("shouldRotateSecret = true, want false when both null")
	}
}

// fakePrivate 是 privateStateGetter/Setter 的最小實作，讓 guard 的邏輯可以在
// 不啟動整個 terraform 的情況下單元測試。
type fakePrivate struct{ m map[string][]byte }

func newFakePrivate() *fakePrivate { return &fakePrivate{m: map[string][]byte{}} }

func (f *fakePrivate) GetKey(_ context.Context, key string) ([]byte, diag.Diagnostics) {
	return f.m[key], nil
}

func (f *fakePrivate) SetKey(_ context.Context, key string, value []byte) diag.Diagnostics {
	f.m[key] = value
	return nil
}

// TestSecretValueChanged 取代舊的 TestValueChangedWithoutVersionBump：
// value 改成 WriteOnly 之後 plan 與 state 裡都永遠是 null，比不出「值有沒有變」，
// 改由 private state 存的 sha256 承擔這個訊號。
func TestSecretValueChanged(t *testing.T) {
	ctx := context.Background()

	// 沒有任何 private state（import 或舊 state 升級上來）→ known=false，
	// 呼叫端必須放行而不是報錯，否則每次 import 都動不了。
	empty := newFakePrivate()
	var diags diag.Diagnostics
	changed, known := secretValueChanged(ctx, empty, "v1", &diags)
	if known || changed || diags.HasError() {
		t.Errorf("no prior hash: got changed=%v known=%v diags=%v, want false/false/no-error", changed, known, diags)
	}

	// 寫入基準之後：同值 → 沒變。
	p := newFakePrivate()
	if d := setSecretValueHash(ctx, p, "v1"); d.HasError() {
		t.Fatalf("setSecretValueHash: %v", d)
	}
	changed, known = secretValueChanged(ctx, p, "v1", &diags)
	if !known || changed {
		t.Errorf("same value: got changed=%v known=%v, want false/true", changed, known)
	}

	// 換值 → 有變（這就是 guard 要抓的情境）。
	changed, known = secretValueChanged(ctx, p, "v2", &diags)
	if !known || !changed {
		t.Errorf("different value: got changed=%v known=%v, want true/true", changed, known)
	}

	// 壞掉的 private state 當成「沒有基準」，不擋 apply。
	broken := &fakePrivate{m: map[string][]byte{secretValueHashKey: []byte("not json")}}
	changed, known = secretValueChanged(ctx, broken, "v1", &diags)
	if known || changed {
		t.Errorf("corrupt private state: got changed=%v known=%v, want false/false", changed, known)
	}

	// 存進去的必須是雜湊，不能是值本身。
	raw := string(p.m[secretValueHashKey])
	if strings.Contains(raw, "v1") || strings.Contains(raw, "v2") {
		t.Errorf("private state leaks the secret value: %s", raw)
	}
	if !strings.Contains(raw, hashSecretValue("v1")) {
		t.Errorf("private state = %s, want it to contain sha256(v1)", raw)
	}
}

// TestSecretValueFromConfig pins AC#4：空字串必須當場報錯，不能送去 rotate。
func TestSecretValueFromConfig(t *testing.T) {
	var diags diag.Diagnostics
	if v, ok := secretValueFromConfig(secretResourceModel{Value: types.StringValue("real")}, &diags); !ok || v != "real" {
		t.Errorf("valid value: got %q ok=%v", v, ok)
	}
	if diags.HasError() {
		t.Errorf("valid value produced diags: %v", diags)
	}

	for name, m := range map[string]secretResourceModel{
		"empty string": {Value: types.StringValue("")},
		"null":         {Value: types.StringNull()},
		"unknown":      {Value: types.StringUnknown()},
	} {
		var d diag.Diagnostics
		if _, ok := secretValueFromConfig(m, &d); ok {
			t.Errorf("%s: got ok=true, want refusal", name)
		}
		if !d.HasError() {
			t.Errorf("%s: expected an error diagnostic", name)
		}
	}
}

func TestReconcileKey_SameCaseInsensitive_KeepsPrior(t *testing.T) {
	// live 探測：paperclip 把 key 正規化成小寫（"GH_TOKEN" → "gh_token"）。
	// 若只是大小寫不同，保留呼叫端（config/prior state）原本的大小寫，避免每次 Read 都出現假 diff。
	prior := types.StringValue("GH_TOKEN")
	got := reconcileKey(prior, "gh_token")
	if !got.Equal(prior) {
		t.Errorf("reconcileKey = %v, want unchanged prior %v", got, prior)
	}
}

func TestReconcileKey_GenuineDrift_UsesAPIValue(t *testing.T) {
	prior := types.StringValue("gh_token")
	got := reconcileKey(prior, "totally_different_key")
	if got.ValueString() != "totally_different_key" {
		t.Errorf("reconcileKey = %v, want API value totally_different_key", got)
	}
}

func TestReconcileKey_NullPrior_UsesAPIValue(t *testing.T) {
	// import 情境：ImportState 只灌 company_id/id，Key 一開始是 null。
	got := reconcileKey(types.StringNull(), "gh_token")
	if got.ValueString() != "gh_token" {
		t.Errorf("reconcileKey = %v, want API value gh_token", got)
	}
}
