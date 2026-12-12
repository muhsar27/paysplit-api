package reports_test

import (
	"bytes"
	"encoding/csv"
	"strings"
	"testing"
	"time"

	"github.com/muhsar27/paysplit-api/internal/reports"
)

func TestFormatKoboAndStatementTotalsAndPDF(t *testing.T) {
	if got := reports.FormatKobo("NGN", 60000000); got != "NGN 600,000.00" {
		t.Fatalf("expected NGN 600,000.00, got %s", got)
	}
	if got := reports.FormatKobo("NGN", 25050); got != "NGN 250.50" {
		t.Fatalf("expected NGN 250.50, got %s", got)
	}

	now := time.Now().UTC()
	rows := []reports.StatementRow{
		{Date: now, Reference: "tx_sal_1", TxType: "salary_received", Status: "successful", AmountKobo: 60000000, Currency: "NGN"},
		{Date: now, Reference: "tx_wa_1", TxType: "wallet_allocation", Status: "successful", AmountKobo: 20000000, Currency: "NGN"},
		{Date: now, Reference: "tx_trf_1", TxType: "beneficiary_transfer", Status: "successful", AmountKobo: 15000000, Currency: "NGN"},
		{Date: now, Reference: "tx_trf_fail", TxType: "beneficiary_transfer", Status: "failed", AmountKobo: 5000000, Currency: "NGN"},
		{Date: now, Reference: "tx_w2s_1", TxType: "wallet_to_salary", Status: "successful", AmountKobo: 2000000, Currency: "NGN"},
	}

	credits, debits, fees, net := reports.ComputeStatementTotals(rows)
	if credits != 62000000 || debits != 35000000 || fees != 0 || net != 27000000 {
		t.Fatalf("totals mismatch: credits=%d debits=%d fees=%d net=%d", credits, debits, fees, net)
	}

	st := reports.StatementData{
		AccountHolder:    "Ada Okafor",
		AccountNumber:    "9912345678",
		BankName:         "PaySplit Test Bank",
		PeriodFrom:       now.AddDate(0, -1, 0),
		PeriodTo:         now,
		Currency:         "NGN",
		Rows:             rows,
		TotalCreditsKobo: credits,
		TotalDebitsKobo:  debits,
		TotalFeesKobo:    fees,
		NetMovementKobo:  net,
		GeneratedAt:      now,
	}

	csvBytes, err := reports.RenderStatementCSV(st)
	if err != nil {
		t.Fatalf("RenderStatementCSV: %v", err)
	}
	parsed, err := csv.NewReader(bytes.NewReader(csvBytes)).ReadAll()
	if err != nil {
		t.Fatalf("parse CSV: %v", err)
	}
	if len(parsed) != len(rows)+5 {
		t.Fatalf("unexpected CSV row count: got %d want %d", len(parsed), len(rows)+5)
	}
	if !strings.Contains(string(csvBytes), "62000000") || !strings.Contains(string(csvBytes), "35000000") {
		t.Fatalf("CSV missing expected totals:\n%s", string(csvBytes))
	}

	pdfBytes, err := reports.RenderStatementPDF(st)
	if err != nil || !bytes.HasPrefix(pdfBytes, []byte("%PDF-")) {
		t.Fatalf("RenderStatementPDF failed: err=%v len=%d", err, len(pdfBytes))
	}

	rcptPDF, err := reports.RenderReceiptPDF(reports.ReceiptData{
		TransactionID:   "tx-1",
		Reference:       "ref-1",
		TxType:          "wallet_allocation",
		Status:          "successful",
		AmountKobo:      20000000,
		Currency:        "NGN",
		Source:          "Salary Collection Account",
		Destination:     "Wallet: Savings",
		TransactionDate: now,
		IssuedAt:        now,
	})
	if err != nil || !bytes.HasPrefix(rcptPDF, []byte("%PDF-")) {
		t.Fatalf("RenderReceiptPDF failed: err=%v len=%d", err, len(rcptPDF))
	}
}
