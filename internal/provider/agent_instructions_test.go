// internal/provider/agent_instructions_test.go
// Acceptance pins for the two attributes that make an agent REBUILDABLE rather
// than merely importable: `instructions` (the agent's persona, as repo files) and
// `adapter_type` (Bloom runs on "cursor", not the claude_local default).
//
// The load-bearing pin is TestAccAgentResource_instructions step 2: it proves the
// per-file PUT/DELETE update path actually changes content. The OpenAPI schema
// advertises `instructionsBundle` on PATCH /api/agents/{id}, but live returns 200
// and does NOTHING — a provider written from the schema would pass plan/apply and
// silently never update the file. This test fails loudly if anyone "simplifies"
// applyInstructions back to a single PATCH.
package provider

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/tim80411/terraform-provider-paperclip/internal/client"
)

func acctestClient() *client.Client {
	return client.New(os.Getenv("PAPERCLIP_API_BASE"), os.Getenv("PAPERCLIP_API_KEY"))
}

// checkInstructionsFile asserts a file's content via the raw API (not state), so
// a provider that updates state but not live cannot pass.
func checkInstructionsFile(resourceName, path, want string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("%s not in state", resourceName)
		}
		got, err := acctestClient().GetInstructionsFile(context.Background(), rs.Primary.ID, path)
		if err != nil {
			return fmt.Errorf("GetInstructionsFile(%s): %w", path, err)
		}
		if got != want {
			return fmt.Errorf("live %s = %q, want %q", path, got, want)
		}
		return nil
	}
}

// checkInstructionsFileAbsent asserts a path is NOT in the live bundle.
func checkInstructionsFileAbsent(resourceName, path string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("%s not in state", resourceName)
		}
		b, err := acctestClient().GetInstructionsBundle(context.Background(), rs.Primary.ID)
		if err != nil {
			return fmt.Errorf("GetInstructionsBundle: %w", err)
		}
		for _, f := range b.Files {
			if f.Path == path {
				return fmt.Errorf("live still has %s (size %d) — expected it deleted", path, f.Size)
			}
		}
		return nil
	}
}

// checkInstructionsFilePresent is the mirror image: used to prove that DROPPING
// the whole `instructions` block means "stop managing", NOT "delete from live".
func checkInstructionsFilePresent(resourceName, path string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("%s not in state", resourceName)
		}
		b, err := acctestClient().GetInstructionsBundle(context.Background(), rs.Primary.ID)
		if err != nil {
			return fmt.Errorf("GetInstructionsBundle: %w", err)
		}
		for _, f := range b.Files {
			if f.Path == path {
				return nil
			}
		}
		return fmt.Errorf("live lost %s after the instructions block was removed — "+
			"removing the block must UNMANAGE, never destroy", path)
	}
}

func checkAgentAdapterType(resourceName, want string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("%s not in state", resourceName)
		}
		got, err := acctestClient().GetAgent(context.Background(), rs.Primary.ID)
		if err != nil {
			return fmt.Errorf("GetAgent: %w", err)
		}
		if got.AdapterType != want {
			return fmt.Errorf("live adapterType = %q, want %q", got.AdapterType, want)
		}
		return nil
	}
}

func TestAccAgentResource_instructions(t *testing.T) {
	name := fmt.Sprintf("tfacc-scratch-instr-%d", time.Now().Unix())

	// 三段 config：建立（2 檔）→ 改內容 + 砍掉 History.md → 整塊移除。
	cfg := func(body string) string {
		return fmt.Sprintf(`
resource "paperclip_company" "s" { name = %q }

resource "paperclip_agent" "a" {
  company_id = paperclip_company.s.id
  name       = "InstrProbe"
  role       = "engineer"
%s
}
`, name, body)
	}

	// ⚠️ adapter = { model = "auto" } 不是裝飾。live 實測（2026-07-29）：把 adapterType
	// 設成 "cursor" 時，paperclip 會**自動塞** adapterConfig.model = "auto"。config 若不
	// 宣告 adapter，Read 就會讀回這個 server 自產的 model，refresh plan 永遠非空。
	// 這是 PCOPS-3 影子公司比對時要預期的差異之一，不是 provider 的 bug。
	const twoFiles = `
  adapter_type = "cursor"
  adapter      = { model = "auto" }
  instructions = {
    entry_file = "AGENTS.md"
    files = {
      "AGENTS.md"  = "# Probe\n\n第一版人格。\n"
      "History.md" = "初版。\n"
    }
  }`

	const oneFileChanged = `
  adapter_type = "claude_local"
  adapter      = { model = "auto" }
  instructions = {
    entry_file = "AGENTS.md"
    files = {
      "AGENTS.md" = "# Probe\n\n第二版人格。\n"
    }
  }`

	const noInstructions = `
  adapter_type = "claude_local"
  adapter      = { model = "auto" }`

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6Factories(),
		PreCheck:                 func() { preCheck(t) },
		Steps: []resource.TestStep{
			{ // 1. create 帶 instructionsBundle + 非預設 adapterType
				Config: cfg(twoFiles),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("paperclip_agent.a", "instructions.entry_file", "AGENTS.md"),
					resource.TestCheckResourceAttr("paperclip_agent.a", "adapter_type", "cursor"),
					checkAgentAdapterType("paperclip_agent.a", "cursor"),
					checkInstructionsFile("paperclip_agent.a", "AGENTS.md", "# Probe\n\n第一版人格。\n"),
					checkInstructionsFile("paperclip_agent.a", "History.md", "初版。\n"),
				),
			},
			{ // 2. 改內容 + 刪檔 + 換 adapter_type（就地，不重建）
				Config: cfg(oneFileChanged),
				Check: resource.ComposeAggregateTestCheckFunc(
					// 這一行就是 PATCH-is-a-no-op 的護欄：內容真的變了才會過。
					checkInstructionsFile("paperclip_agent.a", "AGENTS.md", "# Probe\n\n第二版人格。\n"),
					checkInstructionsFileAbsent("paperclip_agent.a", "History.md"),
					checkAgentAdapterType("paperclip_agent.a", "claude_local"),
				),
			},
			{ // 3. 移除整個 instructions 區塊 = 不再管理，live 檔案必須留著
				Config: cfg(noInstructions),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr("paperclip_agent.a", "instructions.entry_file"),
					checkInstructionsFilePresent("paperclip_agent.a", "AGENTS.md"),
				),
			},
		},
	})
}

// TestAccAgentResource_adapterTypeDefault pins AC#3's no-drift requirement: an
// agent that never declares adapter_type must converge on the claude_local default
// and produce an EMPTY plan afterwards. If adapter_type were given a schema Default
// instead of Optional+Computed, this still passes — but the sibling case (live is
// "cursor", config is silent) would break, which is why `instructions` step 1 above
// declares "cursor" explicitly and this one declares nothing.
func TestAccAgentResource_adapterTypeDefault(t *testing.T) {
	name := fmt.Sprintf("tfacc-scratch-atype-%d", time.Now().Unix())

	config := fmt.Sprintf(`
resource "paperclip_company" "s" { name = %q }

resource "paperclip_agent" "a" {
  company_id = paperclip_company.s.id
  name       = "TypeProbe"
  role       = "engineer"
}
`, name)

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6Factories(),
		PreCheck:                 func() { preCheck(t) },
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("paperclip_agent.a", "adapter_type", defaultAdapterType),
					checkAgentAdapterType("paperclip_agent.a", defaultAdapterType),
					// 沒宣告 instructions → state 必須是 null，Read 完全不碰它。
					resource.TestCheckNoResourceAttr("paperclip_agent.a", "instructions.entry_file"),
				),
			},
			{ // refresh-only：確認補了 schema 之後不會冒出假 diff（AC#8 的單元版）
				Config:   config,
				PlanOnly: true,
			},
		},
	})
}
