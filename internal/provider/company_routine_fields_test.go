// internal/provider/company_routine_fields_test.go
// Acceptance pins for the fields PCOPS-1 AC#4/#5 added: the 11 company settings
// that PATCH /api/companies/{companyId} supports, and the routine's
// project/goal/priority/policy wiring.
//
// The shared theme is Optional+Computed WITHOUT a schema Default. Each test has a
// second PlanOnly step: declaring nothing must produce an EMPTY plan even though
// live has non-null values for every one of these fields. A Default would break
// exactly that — which is how the 21 live Zhiri resources would have started
// drifting the moment this schema landed.
package provider

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/tim80411/terraform-provider-paperclip/internal/client"
)

// checkCompanyLive asserts the live company record, not just state.
func checkCompanyLive(resourceName string, want func(*client.Company) error) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("%s not in state", resourceName)
		}
		got, err := acctestClient().GetCompany(context.Background(), rs.Primary.ID)
		if err != nil {
			return fmt.Errorf("GetCompany: %w", err)
		}
		return want(got)
	}
}

func TestAccCompanyResource_extendedFields(t *testing.T) {
	name := fmt.Sprintf("tfacc-scratch-cfields-%d", time.Now().Unix())

	bare := fmt.Sprintf(`resource "paperclip_company" "s" { name = %q }`, name)

	full := fmt.Sprintf(`
resource "paperclip_company" "s" {
  name                                  = %q
  attachment_max_bytes                  = 2097152
  status                                = "paused"
  require_board_approval_for_new_agents = true
  feedback_data_sharing_enabled         = true
  brand_color                           = "#1a2b3c"
}
`, name)

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6Factories(),
		PreCheck:                 func() { preCheck(t) },
		Steps: []resource.TestStep{
			{ // 1. 什麼都不宣告 → 讀回 live 預設值，且不產生 diff
				Config: bare,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("paperclip_company.s", "status", "active"),
					resource.TestCheckResourceAttrSet("paperclip_company.s", "attachment_max_bytes"),
					resource.TestCheckResourceAttr("paperclip_company.s", "spent_monthly_cents", "0"),
					resource.TestCheckResourceAttr("paperclip_company.s", "require_board_approval_for_new_agents", "false"),
				),
			},
			{ // 2. 沒宣告 = 沒 diff（Default 會在這裡爆掉）
				Config:   bare,
				PlanOnly: true,
			},
			{ // 3. 宣告 5 個欄位（含一個 POST 不支援、只能 PATCH 的 brand_color）
				Config: full,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("paperclip_company.s", "brand_color", "#1a2b3c"),
					checkCompanyLive("paperclip_company.s", func(c *client.Company) error {
						if c.Status != "paused" {
							return fmt.Errorf("live status = %q, want paused", c.Status)
						}
						if c.AttachmentMaxBytes != 2097152 {
							return fmt.Errorf("live attachmentMaxBytes = %d, want 2097152", c.AttachmentMaxBytes)
						}
						if !c.RequireBoardApprovalForNewAgents {
							return fmt.Errorf("live requireBoardApprovalForNewAgents = false, want true")
						}
						if c.BrandColor == nil || *c.BrandColor != "#1a2b3c" {
							return fmt.Errorf("live brandColor = %v, want #1a2b3c", c.BrandColor)
						}
						return nil
					}),
				),
			},
			{ // 4. 冪等
				Config:   full,
				PlanOnly: true,
			},
		},
	})
}

func TestAccRoutineResource_projectGoalPriority(t *testing.T) {
	name := fmt.Sprintf("tfacc-scratch-rfields-%d", time.Now().Unix())

	cfg := func(routineBody string) string {
		return fmt.Sprintf(`
resource "paperclip_company" "s" { name = %q }

resource "paperclip_agent" "a" {
  company_id = paperclip_company.s.id
  name       = "RoutineOwner"
  role       = "engineer"
  adapter    = { model = %q }
}

resource "paperclip_project" "p" {
  company_id = paperclip_company.s.id
  name       = "Rebuild target"
}

resource "paperclip_routine" "r" {
  company_id        = paperclip_company.s.id
  title             = "nightly"
  status            = "paused"
  assignee_agent_id = paperclip_agent.a.id
%s
}
`, name, testAccModel(), routineBody)
	}

	const wired = `
  project_id         = paperclip_project.p.id
  priority           = "high"
  concurrency_policy = "skip_if_active"
  catch_up_policy    = "skip_missed"`

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6Factories(),
		PreCheck:                 func() { preCheck(t) },
		Steps: []resource.TestStep{
			{ // 1. 不宣告 → 讀回 server 預設，無 diff
				Config: cfg(""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("paperclip_routine.r", "priority", "medium"),
					resource.TestCheckResourceAttrSet("paperclip_routine.r", "concurrency_policy"),
				),
			},
			{
				Config:   cfg(""),
				PlanOnly: true,
			},
			{ // 2. 掛上 project + 改 priority/policy —— 這是 Zhiri chief_daily 的形狀
				Config: cfg(wired),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("paperclip_routine.r", "priority", "high"),
					resource.TestCheckResourceAttr("paperclip_routine.r", "concurrency_policy", "skip_if_active"),
					resource.TestCheckResourceAttrPair(
						"paperclip_routine.r", "project_id", "paperclip_project.p", "id"),
					func(s *terraform.State) error {
						rs := s.RootModule().Resources["paperclip_routine.r"]
						got, err := acctestClient().GetRoutine(context.Background(), rs.Primary.ID)
						if err != nil {
							return err
						}
						if got.ProjectID == nil {
							return fmt.Errorf("live projectId is null — the create/update path dropped it")
						}
						if got.Priority != "high" {
							return fmt.Errorf("live priority = %q, want high", got.Priority)
						}
						return nil
					},
				),
			},
			{
				Config:   cfg(wired),
				PlanOnly: true,
			},
		},
	})
}
