package reports

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"strings"
	"time"

	"github.com/go-pdf/fpdf"
)

// FormatKobo formats integer minor units (kobo) as NGN with 2 decimal places using integer math only.
func FormatKobo(currency string, kobo int64) string {
	if currency == "" {
		currency = "NGN"
	}
	neg := kobo < 0
	if neg {
		kobo = -kobo
	}
	naira := kobo / 100
	rem := kobo % 100
	s := formatWithCommas(naira)
	if neg {
		return fmt.Sprintf("-%s %s.%02d", currency, s, rem)
	}
	return fmt.Sprintf("%s %s.%02d", currency, s, rem)
}

func formatWithCommas(n int64) string {
	raw := fmt.Sprintf("%d", n)
	if len(raw) <= 3 {
		return raw
	}
	var b strings.Builder
	rem := len(raw) % 3
	if rem > 0 {
		b.WriteString(raw[:rem])
		b.WriteByte(',')
	}
	for i := rem; i < len(raw); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(raw[i : i+3])
	}
	return b.String()
}

type ReceiptData struct {
	TransactionID     string
	Reference         string
	TxType            string
	Status            string
	AmountKobo        int64
	FeeKobo           int64
	Currency          string
	Source            string
	Destination       string
	ProviderReference string
	Description       string
	TransactionDate   time.Time
	IssuedAt          time.Time
}

type StatementRow struct {
	Date        time.Time
	Reference   string
	TxType      string
	Status      string
	Source      string
	Destination string
	AmountKobo  int64
	FeeKobo     int64
	Currency    string
	Description string
}

type StatementData struct {
	AccountHolder     string
	AccountNumber     string
	BankName          string
	PeriodFrom        time.Time
	PeriodTo          time.Time
	Currency          string
	Rows              []StatementRow
	TotalCreditsKobo  int64
	TotalDebitsKobo   int64
	TotalFeesKobo     int64
	NetMovementKobo   int64
	GeneratedAt       time.Time
}

// ComputeStatementTotals derives authoritative totals strictly from the statement's successful rows.
func ComputeStatementTotals(rows []StatementRow) (credits, debits, fees, net int64) {
	for _, r := range rows {
		if r.Status != "successful" {
			continue
		}
		fees += r.FeeKobo
		switch r.TxType {
		case "salary_received", "reversal":
			credits += r.AmountKobo
		case "wallet_allocation", "beneficiary_transfer", "fee":
			debits += r.AmountKobo
		case "wallet_to_salary":
			// Internal movement back to salary account (credited back to collection)
			credits += r.AmountKobo
		}
	}
	net = credits - debits - fees
	return credits, debits, fees, net
}

// RenderReceiptPDF builds a clean, authoritative PDF transaction receipt using fpdf.
func RenderReceiptPDF(r ReceiptData) ([]byte, error) {
	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.AddPage()

	pdf.SetFont("Arial", "B", 18)
	pdf.Cell(0, 10, "PaySplit Transaction Receipt")
	pdf.Ln(10)

	pdf.SetFont("Arial", "", 10)
	pdf.Cell(0, 6, "Issued: "+r.IssuedAt.UTC().Format(time.RFC3339))
	pdf.Ln(10)

	addRow := func(label, val string) {
		pdf.SetFont("Arial", "B", 10)
		pdf.CellFormat(50, 8, label, "1", 0, "L", false, 0, "")
		pdf.SetFont("Arial", "", 10)
		pdf.CellFormat(140, 8, val, "1", 1, "L", false, 0, "")
	}

	addRow("Transaction ID", r.TransactionID)
	addRow("Reference", r.Reference)
	addRow("Type", r.TxType)
	addRow("Status", strings.ToUpper(r.Status))
	addRow("Amount", FormatKobo(r.Currency, r.AmountKobo))
	addRow("Fee", FormatKobo(r.Currency, r.FeeKobo))
	addRow("Source", r.Source)
	addRow("Destination", r.Destination)
	if r.ProviderReference != "" {
		addRow("Provider Reference", r.ProviderReference)
	}
	addRow("Description", r.Description)
	addRow("Transaction Date", r.TransactionDate.UTC().Format(time.RFC3339))

	var buf bytes.Buffer
	if err := pdf.Output(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// RenderStatementCSV generates an RFC 4180 CSV account statement with reconciled summary totals.
func RenderStatementCSV(st StatementData) ([]byte, error) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)

	_ = w.Write([]string{"Date (UTC)", "Reference", "Type", "Status", "Source", "Destination", "Amount (kobo)", "Amount Formatted", "Fee (kobo)", "Description"})
	for _, r := range st.Rows {
		_ = w.Write([]string{
			r.Date.UTC().Format(time.RFC3339),
			r.Reference,
			r.TxType,
			r.Status,
			r.Source,
			r.Destination,
			fmt.Sprintf("%d", r.AmountKobo),
			FormatKobo(r.Currency, r.AmountKobo),
			fmt.Sprintf("%d", r.FeeKobo),
			r.Description,
		})
	}

	// Summary footer rows (padded to 10 columns for strict RFC 4180 rectangular CSV compatibility)
	_ = w.Write([]string{"SUMMARY", "Total Credits", "", "", "", "", fmt.Sprintf("%d", st.TotalCreditsKobo), FormatKobo(st.Currency, st.TotalCreditsKobo), "", ""})
	_ = w.Write([]string{"SUMMARY", "Total Debits", "", "", "", "", fmt.Sprintf("%d", st.TotalDebitsKobo), FormatKobo(st.Currency, st.TotalDebitsKobo), "", ""})
	_ = w.Write([]string{"SUMMARY", "Total Fees", "", "", "", "", fmt.Sprintf("%d", st.TotalFeesKobo), FormatKobo(st.Currency, st.TotalFeesKobo), "", ""})
	_ = w.Write([]string{"SUMMARY", "Net Movement", "", "", "", "", fmt.Sprintf("%d", st.NetMovementKobo), FormatKobo(st.Currency, st.NetMovementKobo), "", ""})

	w.Flush()
	return buf.Bytes(), w.Error()
}

// RenderStatementPDF builds a PDF account statement with reconciled totals using fpdf.
func RenderStatementPDF(st StatementData) ([]byte, error) {
	pdf := fpdf.New("L", "mm", "A4", "")
	pdf.AddPage()

	pdf.SetFont("Arial", "B", 16)
	pdf.Cell(0, 9, "PaySplit Account Statement")
	pdf.Ln(8)

	pdf.SetFont("Arial", "", 10)
	pdf.Cell(0, 6, fmt.Sprintf("Holder: %s | Account: %s (%s)", st.AccountHolder, st.AccountNumber, st.BankName))
	pdf.Ln(6)
	pdf.Cell(0, 6, fmt.Sprintf("Period: %s to %s | Generated: %s",
		st.PeriodFrom.UTC().Format("2006-01-02"), st.PeriodTo.UTC().Format("2006-01-02"), st.GeneratedAt.UTC().Format(time.RFC3339)))
	pdf.Ln(8)

	// Summary bar
	pdf.SetFont("Arial", "B", 10)
	pdf.Cell(0, 7, fmt.Sprintf("Credits: %s   |   Debits: %s   |   Fees: %s   |   Net: %s",
		FormatKobo(st.Currency, st.TotalCreditsKobo),
		FormatKobo(st.Currency, st.TotalDebitsKobo),
		FormatKobo(st.Currency, st.TotalFeesKobo),
		FormatKobo(st.Currency, st.NetMovementKobo),
	))
	pdf.Ln(9)

	// Table header
	pdf.SetFont("Arial", "B", 9)
	pdf.CellFormat(32, 7, "Date", "1", 0, "L", false, 0, "")
	pdf.CellFormat(50, 7, "Reference", "1", 0, "L", false, 0, "")
	pdf.CellFormat(36, 7, "Type", "1", 0, "L", false, 0, "")
	pdf.CellFormat(24, 7, "Status", "1", 0, "L", false, 0, "")
	pdf.CellFormat(65, 7, "Destination", "1", 0, "L", false, 0, "")
	pdf.CellFormat(38, 7, "Amount", "1", 0, "R", false, 0, "")
	pdf.CellFormat(28, 7, "Fee", "1", 1, "R", false, 0, "")

	pdf.SetFont("Arial", "", 8)
	for _, r := range st.Rows {
		ref := r.Reference
		if len(ref) > 28 {
			ref = ref[:28]
		}
		dest := r.Destination
		if len(dest) > 36 {
			dest = dest[:36]
		}
		pdf.CellFormat(32, 6, r.Date.UTC().Format("2006-01-02 15:04"), "1", 0, "L", false, 0, "")
		pdf.CellFormat(50, 6, ref, "1", 0, "L", false, 0, "")
		pdf.CellFormat(36, 6, r.TxType, "1", 0, "L", false, 0, "")
		pdf.CellFormat(24, 6, r.Status, "1", 0, "L", false, 0, "")
		pdf.CellFormat(65, 6, dest, "1", 0, "L", false, 0, "")
		pdf.CellFormat(38, 6, FormatKobo(r.Currency, r.AmountKobo), "1", 0, "R", false, 0, "")
		pdf.CellFormat(28, 6, FormatKobo(r.Currency, r.FeeKobo), "1", 1, "R", false, 0, "")
	}

	var buf bytes.Buffer
	if err := pdf.Output(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
