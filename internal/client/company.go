package client

import "context"

// Company mirrors GET /api/companies/{companyId}.
//
// 可為 null 的欄位用 *string 承接，才分得出「null」與「空字串」——
// live 探測（2026-07-29）：brandColor / logoAssetId / feedbackDataSharing*
// 三個 consent 欄位在沒設定時都是 JSON null，不是 ""。
//
// issuePrefix 刻意不在此：POST 與 PATCH 都不接受它，server 自產（取公司名前三字母大寫）。
// 這是真限制，不是 provider 漏抓——重建出來的公司拿不到原本的 prefix。
type Company struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// BudgetMonthlyCents: DB default 0（無 omitempty——0 有語意：預設/無上限）。
	// 只由 paperclip_company_budget resource 管理；company resource 不碰它。
	BudgetMonthlyCents int64 `json:"budgetMonthlyCents"`

	AttachmentMaxBytes       int64   `json:"attachmentMaxBytes"`
	DefaultResponsibleUserID *string `json:"defaultResponsibleUserId"`
	Status                   string  `json:"status,omitempty"`
	// SpentMonthlyCents 是 float64 不是 int64：server 每次讀取都用
	// `coalesce(sum(cost_events.cost_cents), 0)::double precision` 現算本月（UTC）花費
	// （/app/server/src/services/companies.ts 的 hydrateCompanySpend），
	// 走 API 金鑰計費的 agent 會產生小數 cents。2026-12-07 live 實測讀回 34.91987，
	// int64 解碼直接失敗。寫入端（CompanyUpdateInput）仍是整數，見下方。
	SpentMonthlyCents                float64 `json:"spentMonthlyCents"`
	RequireBoardApprovalForNewAgents bool    `json:"requireBoardApprovalForNewAgents"`
	FeedbackDataSharingEnabled       bool    `json:"feedbackDataSharingEnabled"`
	FeedbackDataSharingConsentAt     *string `json:"feedbackDataSharingConsentAt"`
	FeedbackDataSharingConsentByUser *string `json:"feedbackDataSharingConsentByUserId"`
	FeedbackDataSharingTermsVersion  *string `json:"feedbackDataSharingTermsVersion"`
	BrandColor                       *string `json:"brandColor"`
	LogoAssetID                      *string `json:"logoAssetId"`
}

// CompanyCreateInput is POST /api/companies. 它只吃 5 個欄位——其餘 9 個
// PATCH 才支援，所以 Create 之後需要一次補 PATCH（見 company_resource.go）。
type CompanyCreateInput struct {
	Name                     string  `json:"name"`
	Description              string  `json:"description,omitempty"`
	AttachmentMaxBytes       *int64  `json:"attachmentMaxBytes,omitempty"`
	DefaultResponsibleUserID *string `json:"defaultResponsibleUserId,omitempty"`
}

// 指標 + omitempty：nil 欄位不進 JSON body → API partial-merge 保留（spec §6.3）
//
// bool / int64 也用指標：omitempty 判的是「指標是否為 nil」而非 pointee 的零值，
// 所以 false 與 0 都送得出去（若用 `bool + omitempty`，false 會被吃掉）。
type CompanyUpdateInput struct {
	Name                     *string `json:"name,omitempty"`
	Description              *string `json:"description,omitempty"`
	AttachmentMaxBytes       *int64  `json:"attachmentMaxBytes,omitempty"`
	DefaultResponsibleUserID *string `json:"defaultResponsibleUserId,omitempty"`
	Status                   *string `json:"status,omitempty"`
	// 讀回是 float64，寫入卻是 *int64：server 的 updateCompanySchema 驗
	// `spentMonthlyCents: z.number().int().nonnegative()`，送小數會 400。
	SpentMonthlyCents                *int64  `json:"spentMonthlyCents,omitempty"`
	RequireBoardApprovalForNewAgents *bool   `json:"requireBoardApprovalForNewAgents,omitempty"`
	FeedbackDataSharingEnabled       *bool   `json:"feedbackDataSharingEnabled,omitempty"`
	FeedbackDataSharingConsentAt     *string `json:"feedbackDataSharingConsentAt,omitempty"`
	FeedbackDataSharingConsentByUser *string `json:"feedbackDataSharingConsentByUserId,omitempty"`
	FeedbackDataSharingTermsVersion  *string `json:"feedbackDataSharingTermsVersion,omitempty"`
	BrandColor                       *string `json:"brandColor,omitempty"`
	LogoAssetID                      *string `json:"logoAssetId,omitempty"`
}

// IsEmpty reports whether the input would produce an empty PATCH body (nothing
// changed) — the caller skips the HTTP round-trip entirely.
func (in CompanyUpdateInput) IsEmpty() bool {
	return in.Name == nil && in.Description == nil && in.AttachmentMaxBytes == nil &&
		in.DefaultResponsibleUserID == nil && in.Status == nil && in.SpentMonthlyCents == nil &&
		in.RequireBoardApprovalForNewAgents == nil && in.FeedbackDataSharingEnabled == nil &&
		in.FeedbackDataSharingConsentAt == nil && in.FeedbackDataSharingConsentByUser == nil &&
		in.FeedbackDataSharingTermsVersion == nil && in.BrandColor == nil && in.LogoAssetID == nil
}

func (c *Client) CreateCompany(ctx context.Context, in CompanyCreateInput) (*Company, error) {
	var out Company
	if err := c.do(ctx, "POST", "/api/companies", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GET /api/companies 回傳全公司陣列（server route 實證：res.json(result.filter(...))）。
func (c *Client) ListCompanies(ctx context.Context) ([]Company, error) {
	var out []Company
	if err := c.do(ctx, "GET", "/api/companies", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) GetCompany(ctx context.Context, id string) (*Company, error) {
	var out Company
	if err := c.do(ctx, "GET", "/api/companies/"+id, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) UpdateCompany(ctx context.Context, id string, in CompanyUpdateInput) (*Company, error) {
	var out Company
	if err := c.do(ctx, "PATCH", "/api/companies/"+id, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DeleteCompany(ctx context.Context, id string) error {
	return c.do(ctx, "DELETE", "/api/companies/"+id, nil, nil)
}
