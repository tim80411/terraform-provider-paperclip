package client

import (
	"context"
	"net/url"
)

// InstructionsFile is one entry of GET /api/agents/{id}/instructions-bundle .files[].
//
// live 探測（2026-07-29）：沒有任何時間戳。這不是漏抓——欄位就這些，
// 所以「live 與 repo 誰比較新」無法只靠這個 API 回答（見 ops repo 的對應 issue）。
type InstructionsFile struct {
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	Language    string `json:"language,omitempty"`
	Markdown    bool   `json:"markdown,omitempty"`
	IsEntryFile bool   `json:"isEntryFile,omitempty"`
	Editable    bool   `json:"editable,omitempty"`
	Deprecated  bool   `json:"deprecated,omitempty"`
	Virtual     bool   `json:"virtual,omitempty"`
}

// InstructionsBundle is GET /api/agents/{id}/instructions-bundle.
type InstructionsBundle struct {
	Mode      string             `json:"mode,omitempty"`
	RootPath  string             `json:"rootPath,omitempty"`
	EntryFile string             `json:"entryFile,omitempty"`
	Files     []InstructionsFile `json:"files"`
}

// InstructionsBundleInput is the `instructionsBundle` object accepted by
// POST /api/companies/{cid}/agents.
//
// ⚠️ 只在 **create** 有效。`PATCH /api/agents/{id}` 的 schema 也列了
// `instructionsBundle`，但 **live 實測它是 silent no-op**：送
// `{"instructionsBundle":{"files":{"AGENTS.md":"ALPHA2\n"}}}` 回 200，
// 檔案內容完全沒變（2026-07-29 scratch agent 探測，size 6→6 而非 7）。
// 更新一定要走 PutInstructionsFile / DeleteInstructionsFile / SetInstructionsEntryFile。
type InstructionsBundleInput struct {
	EntryFile string            `json:"entryFile,omitempty"`
	Files     map[string]string `json:"files"`
}

type instructionsFileInput struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type instructionsBundlePatchInput struct {
	EntryFile string `json:"entryFile,omitempty"`
}

type instructionsFileResponse struct {
	Content string `json:"content"`
}

// GetInstructionsBundle lists an agent's instruction files (metadata only —
// contents need GetInstructionsFile per path).
func (c *Client) GetInstructionsBundle(ctx context.Context, agentID string) (*InstructionsBundle, error) {
	var out InstructionsBundle
	if err := c.do(ctx, "GET", "/api/agents/"+agentID+"/instructions-bundle", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func instructionsFilePath(agentID, p string) string {
	return "/api/agents/" + agentID + "/instructions-bundle/file?path=" + url.QueryEscape(p)
}

// GetInstructionsFile reads one file's content.
func (c *Client) GetInstructionsFile(ctx context.Context, agentID, p string) (string, error) {
	var out instructionsFileResponse
	if err := c.do(ctx, "GET", instructionsFilePath(agentID, p), nil, &out); err != nil {
		return "", err
	}
	return out.Content, nil
}

// PutInstructionsFile creates or overwrites one file. This is the ONLY working
// update path for instruction contents (see InstructionsBundleInput).
func (c *Client) PutInstructionsFile(ctx context.Context, agentID, p, content string) error {
	return c.do(ctx, "PUT", "/api/agents/"+agentID+"/instructions-bundle/file",
		instructionsFileInput{Path: p, Content: content}, nil)
}

// DeleteInstructionsFile removes one file. The path travels as a query param
// (the OpenAPI doc omits it, but live accepts and honours it — 2026-07-29 probe).
func (c *Client) DeleteInstructionsFile(ctx context.Context, agentID, p string) error {
	return c.do(ctx, "DELETE", instructionsFilePath(agentID, p), nil, nil)
}

// SetInstructionsEntryFile points the bundle at a different entry file. The
// target must already exist (write it with PutInstructionsFile first).
func (c *Client) SetInstructionsEntryFile(ctx context.Context, agentID, entryFile string) error {
	return c.do(ctx, "PATCH", "/api/agents/"+agentID+"/instructions-bundle",
		instructionsBundlePatchInput{EntryFile: entryFile}, nil)
}
