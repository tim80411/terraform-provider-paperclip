// internal/provider/secret_writeonly_test.go
// Acceptance pins for the write-only `value` (PCOPS-2 AC#1–#4, #9).
//
// The point of the whole change is a NEGATIVE property — the secret must not be
// in terraform.tfstate — so these tests assert on the raw state/plan artifacts,
// not just on provider behaviour.
package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// sentinel 值刻意長得像個 token 又絕不可能是別的東西，這樣在 state 裡 grep 才有意義。
const writeOnlySentinel = "ghp_ACCTEST_SENTINEL_4e7b19c0d3a2"
const writeOnlyRotated = "ghp_ACCTEST_ROTATED_88fa2b6c1e05"

// checkStateHasNoSecret walks the ENTIRE terraform state (every resource, every
// attribute) looking for the sentinel. A provider that leaks the value anywhere
// — the secret resource, an agent's env block, an output — fails here.
func checkStateHasNoSecret(sentinels ...string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		for _, ms := range s.Modules {
			for name, rs := range ms.Resources {
				for attr, val := range rs.Primary.Attributes {
					for _, sentinel := range sentinels {
						if strings.Contains(val, sentinel) {
							return fmt.Errorf("secret value leaked into state at %s.%s = %q", name, attr, val)
						}
					}
				}
			}
		}
		return nil
	}
}

// checkSecretValueIsNull pins the state representation: the attribute exists in
// the schema but must be absent/empty in state.
func checkSecretValueIsNull(resourceName string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("%s not in state", resourceName)
		}
		if v, present := rs.Primary.Attributes["value"]; present && v != "" {
			return fmt.Errorf("state has value = %q, want null/empty", v)
		}
		return nil
	}
}

// checkSecretVersion asserts the live secret's latestVersion, proving a rotate
// actually happened (or didn't).
func checkSecretVersion(resourceName string, want int64) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("%s not in state", resourceName)
		}
		companyID := rs.Primary.Attributes["company_id"]
		got, err := acctestClient().GetSecret(context.Background(), companyID, rs.Primary.ID)
		if err != nil {
			return fmt.Errorf("GetSecret: %w", err)
		}
		if got.LatestVersion != want {
			return fmt.Errorf("live latestVersion = %d, want %d", got.LatestVersion, want)
		}
		return nil
	}
}

func TestAccSecretResource_writeOnlyValue(t *testing.T) {
	name := fmt.Sprintf("tfacc-scratch-wo-%d", time.Now().Unix())

	cfg := func(value, version string) string {
		return fmt.Sprintf(`
resource "paperclip_company" "s" { name = %q }

resource "paperclip_company_secret" "k" {
  company_id    = paperclip_company.s.id
  name          = "acctest-token"
  key           = "gh_token"
  value         = %q
  value_version = %q
}
`, name, value, version)
	}

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6Factories(),
		PreCheck:                 func() { preCheck(t) },
		Steps: []resource.TestStep{
			{ // 1. create：值送到 live，但 state 裡查不到
				Config: cfg(writeOnlySentinel, "1"),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkSecretValueIsNull("paperclip_company_secret.k"),
					checkStateHasNoSecret(writeOnlySentinel),
					checkSecretVersion("paperclip_company_secret.k", 1),
				),
			},
			{ // 2. 同值重跑 → 沒有 diff（write-only 不該製造永久漂移）
				Config:   cfg(writeOnlySentinel, "1"),
				PlanOnly: true,
			},
			{ // 3. 換值 + bump version → 真的 rotate（latestVersion 2）
				Config: cfg(writeOnlyRotated, "2"),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkSecretVersion("paperclip_company_secret.k", 2),
					checkStateHasNoSecret(writeOnlySentinel, writeOnlyRotated),
				),
			},
			{ // 4. AC#3：換值但不 bump version → plan 就報錯。
				//    Terraform 看不見 write-only 值，所以沒有這個守衛的話這次 apply
				//    會是個「什麼都不做也什麼都不說」的 no-op。
				Config:      cfg("ghp_ACCTEST_THIRD_VALUE_000111", "2"),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`value changed but value_version was not bumped`),
			},
			{ // 5. AC#4：空字串一律拒絕——送出去會把 live 的 secret 洗成空，
				//    症狀是 agent 認證莫名其妙失敗，而不是 apply 失敗。
				Config:      cfg("", "3"),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`secret value is empty`),
			},
		},
	})
}
