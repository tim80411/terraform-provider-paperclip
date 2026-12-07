// internal/client/company_test.go
package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// GET /api/companies 回傳 JSON 陣列（server 端 res.json(result.filter(...)) 實證）。
func TestListCompanies_ParsesArray(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`[{"id":"c1","name":"Acme"},{"id":"c2","name":"Beta","description":"d2"}]`))
	}))
	defer srv.Close()

	c := New(srv.URL, "tok")
	out, err := c.ListCompanies(context.Background())
	if err != nil {
		t.Fatalf("ListCompanies returned error: %v", err)
	}
	if gotMethod != "GET" || gotPath != "/api/companies" {
		t.Errorf("method/path = %s %s, want GET /api/companies", gotMethod, gotPath)
	}
	if len(out) != 2 {
		t.Fatalf("len = %d, want 2", len(out))
	}
	if out[0].ID != "c1" || out[0].Name != "Acme" {
		t.Errorf("out[0] = %+v", out[0])
	}
	if out[1].ID != "c2" || out[1].Name != "Beta" || out[1].Description != "d2" {
		t.Errorf("out[1] = %+v", out[1])
	}
}

// 2026-12-07 live 讀回 "spentMonthlyCents": 34.91987（有 agent 改走 API 金鑰計費後，
// server 用 double precision 現算本月花費）。int64 欄位會讓整個 GET 解碼失敗：
//
//	json: cannot unmarshal number 34.91987 into Go struct field Company.spentMonthlyCents of type int64
func TestGetCompany_DecodesFractionalSpentMonthlyCents(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"id":"c1","name":"Acme","budgetMonthlyCents":0,` +
			`"spentMonthlyCents":34.91987,"attachmentMaxBytes":10485760,"status":"active"}`))
	}))
	defer srv.Close()

	got, err := New(srv.URL, "tok").GetCompany(context.Background(), "c1")
	if err != nil {
		t.Fatalf("GetCompany returned error: %v", err)
	}
	if gotPath != "/api/companies/c1" {
		t.Errorf("path = %s, want /api/companies/c1", gotPath)
	}
	if got.SpentMonthlyCents != 34.91987 {
		t.Errorf("SpentMonthlyCents = %v, want 34.91987", got.SpentMonthlyCents)
	}
	if got.BudgetMonthlyCents != 0 || got.AttachmentMaxBytes != 10485760 {
		t.Errorf("鄰近欄位解碼錯：budget=%d attachment=%d", got.BudgetMonthlyCents, got.AttachmentMaxBytes)
	}
}

// 寫入端仍送整數：server 的 updateCompanySchema 是 z.number().int().nonnegative()。
func TestCompanyUpdateInput_SpentMonthlyCentsIsInteger(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"id":"c1","name":"Acme","spentMonthlyCents":12.5}`))
	}))
	defer srv.Close()

	zero := int64(0)
	got, err := New(srv.URL, "tok").UpdateCompany(context.Background(), "c1", CompanyUpdateInput{SpentMonthlyCents: &zero})
	if err != nil {
		t.Fatalf("UpdateCompany returned error: %v", err)
	}
	if body != `{"spentMonthlyCents":0}` {
		t.Errorf("PATCH body = %s, want {\"spentMonthlyCents\":0}", body)
	}
	if got.SpentMonthlyCents != 12.5 {
		t.Errorf("回應的 SpentMonthlyCents = %v, want 12.5（server 讀回一律是現算值）", got.SpentMonthlyCents)
	}
}

func TestListCompanies_EmptyArray(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	c := New(srv.URL, "tok")
	out, err := c.ListCompanies(context.Background())
	if err != nil {
		t.Fatalf("ListCompanies returned error: %v", err)
	}
	if len(out) != 0 {
		t.Errorf("len = %d, want 0", len(out))
	}
}
