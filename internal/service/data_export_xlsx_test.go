package service

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type parsedXLSXWorksheet struct {
	XMLName    xml.Name        `xml:"worksheet"`
	SheetViews []parsedXLSXSV  `xml:"sheetViews>sheetView"`
	Cols       []parsedXLSXCol `xml:"cols>col"`
	Rows       []parsedXLSXRow `xml:"sheetData>row"`
	AutoFilter *struct {
		Ref string `xml:"ref,attr"`
	} `xml:"autoFilter"`
}

type parsedXLSXSV struct {
	Pane *struct {
		YSplit      int    `xml:"ySplit,attr"`
		TopLeftCell string `xml:"topLeftCell,attr"`
		State       string `xml:"state,attr"`
	} `xml:"pane"`
}

type parsedXLSXCol struct {
	Min   int `xml:"min,attr"`
	Max   int `xml:"max,attr"`
	Width int `xml:"width,attr"`
}

type parsedXLSXRow struct {
	R     uint64           `xml:"r,attr"`
	Cells []parsedXLSXCell `xml:"c"`
}

type parsedXLSXCell struct {
	R    string  `xml:"r,attr"`
	S    string  `xml:"s,attr"`
	T    string  `xml:"t,attr"`
	V    *string `xml:"v"`
	F    *string `xml:"f"`
	Text *string `xml:"is>t"`
}

func xlsxStrPtr(s string) *string { return &s }

func openXLSXFromOuterZip(t *testing.T, outerZip []byte) (model.DataExportManifest, *zip.Reader, parsedXLSXWorksheet, string) {
	t.Helper()
	outer, err := zip.NewReader(bytes.NewReader(outerZip), int64(len(outerZip)))
	if err != nil {
		t.Fatalf("open outer zip: %v", err)
	}
	if len(outer.File) != 2 || outer.File[0].Name != "export.xlsx" || outer.File[1].Name != "manifest.json" {
		t.Fatalf("unexpected outer zip entries: %+v", outer.File)
	}
	if outer.File[0].Method != zip.Store {
		t.Fatalf("outer export.xlsx method = %d, want zip.Store (%d)", outer.File[0].Method, zip.Store)
	}
	rc0, err := outer.File[0].Open()
	if err != nil {
		t.Fatalf("open export.xlsx entry: %v", err)
	}
	xlsxBytes, err := io.ReadAll(rc0)
	_ = rc0.Close()
	if err != nil {
		t.Fatalf("read export.xlsx entry: %v", err)
	}

	rc1, err := outer.File[1].Open()
	if err != nil {
		t.Fatalf("open manifest.json entry: %v", err)
	}
	manifestBytes, err := io.ReadAll(rc1)
	_ = rc1.Close()
	if err != nil {
		t.Fatalf("read manifest.json entry: %v", err)
	}
	var manifest model.DataExportManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	sum := sha256.Sum256(xlsxBytes)
	if manifest.DataFile != "export.xlsx" || manifest.Format != model.DataExportFormatXLSX {
		t.Fatalf("unexpected manifest format/dataFile: %+v", manifest)
	}
	if manifest.DataFileSHA256 != hex.EncodeToString(sum[:]) || manifest.DataFileBytes != int64(len(xlsxBytes)) {
		t.Fatalf("manifest dataFile digest/bytes mismatch: manifest=%s/%d actual=%s/%d",
			manifest.DataFileSHA256, manifest.DataFileBytes, hex.EncodeToString(sum[:]), len(xlsxBytes))
	}

	inner, err := zip.NewReader(bytes.NewReader(xlsxBytes), int64(len(xlsxBytes)))
	if err != nil {
		t.Fatalf("open inner export.xlsx zip: %v", err)
	}
	wantParts := []string{
		"[Content_Types].xml",
		"_rels/.rels",
		"xl/workbook.xml",
		"xl/_rels/workbook.xml.rels",
		"xl/styles.xml",
		"xl/worksheets/sheet1.xml",
	}
	if len(inner.File) != len(wantParts) {
		t.Fatalf("inner xlsx parts = %d, want %d", len(inner.File), len(wantParts))
	}
	var sheetXML string
	for i, part := range wantParts {
		f := inner.File[i]
		if f.Name != part {
			t.Fatalf("inner part[%d] = %q, want %q", i, f.Name, part)
		}
		if f.Method != zip.Deflate {
			t.Fatalf("inner part %q method = %d, want zip.Deflate", f.Name, f.Method)
		}
		pr, err := f.Open()
		if err != nil {
			t.Fatalf("open inner part %q: %v", f.Name, err)
		}
		raw, err := io.ReadAll(pr)
		_ = pr.Close()
		if err != nil {
			t.Fatalf("read inner part %q: %v", f.Name, err)
		}
		// Every OOXML part must be well-formed XML.
		var probe any
		if err := xml.Unmarshal(raw, &probe); err != nil {
			t.Fatalf("invalid XML in %q: %v\n%s", f.Name, err, string(raw))
		}
		if f.Name == "xl/worksheets/sheet1.xml" {
			sheetXML = string(raw)
		}
	}

	var sheet parsedXLSXWorksheet
	if err := xml.Unmarshal([]byte(sheetXML), &sheet); err != nil {
		t.Fatalf("unmarshal sheet1.xml: %v", err)
	}
	return manifest, inner, sheet, sheetXML
}

func TestExportArchiveBuilder_XLSXSecurityLosslessnessAndDeterminism(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 15, 31, 987654321, time.UTC)
	reviewer := uint64(1)
	ticket := model.DataExportTicket{
		ID: 99, TargetResourceID: 22, Engine: model.DataExportEngineMySQL,
		DatabaseName: "shop_demo", StatementSHA256: strings.Repeat("a", 64),
		SpecSHA256: strings.Repeat("b", 64), Format: model.DataExportFormatXLSX,
		MaxRows: 100, MaskingMode: model.DataExportMaskingModeRedactMasked,
		RequesterUserID: 7, ReviewerUserID: &reviewer,
	}

	columns := []string{"id", "snowflake_id", "amount", "=bad_header", "zip_code", "email", "notes"}
	maskedCols := []string{"email"}
	colMasked := []bool{false, false, false, false, false, true, false}
	colNumeric := []bool{true, true, true, false, false, true, false}

	buildOnce := func() ([]byte, string) {
		b, err := newExportArchiveBuilderWithMeta(ticket, columns, maskedCols, colMasked, colNumeric, now, model.MaxDataExportArchiveBytes)
		if err != nil {
			t.Fatalf("newExportArchiveBuilderWithMeta: %v", err)
		}
		rows := [][]*string{
			{
				xlsxStrPtr("42"),
				xlsxStrPtr("9007199254740993"), // 16 digits -> lossless inlineStr
				xlsxStrPtr("-123.45"),
				xlsxStrPtr("=HYPERLINK(\"http://evil.test\",\"click\")"),
				xlsxStrPtr("00123"), // string col -> never numeric
				xlsxStrPtr(maskedReplacement),
				xlsxStrPtr("ok\x00\x01\x08\x0b\x0c\x1f\tline1\nline2 & <tag> 中文"),
			},
			{
				xlsxStrPtr("0"),
				xlsxStrPtr("1000000000000000"), // 16 digits -> inlineStr
				xlsxStrPtr("999999999999999"),  // 15 digits -> numeric
				xlsxStrPtr("\x00=CMD|' /C calc'!A0"),
				xlsxStrPtr("42"), // string col even though digits -> inlineStr
				nil,              // SQL NULL -> omitted <c>
				xlsxStrPtr("  +SUM(A1:A2)"),
			},
			{
				nil, nil, nil, nil, nil, nil, nil, // All-NULL row
			},
		}
		for _, r := range rows {
			if err := b.WriteRowTyped(r, colNumeric); err != nil {
				t.Fatalf("WriteRowTyped: %v", err)
			}
		}
		zipBytes, sha, err := b.Finish(uint64(len(rows)), false)
		if err != nil {
			t.Fatalf("Finish: %v", err)
		}
		return zipBytes, sha
	}

	zip1, sha1 := buildOnce()
	zip2, sha2 := buildOnce()
	if sha1 != sha2 || !bytes.Equal(zip1, zip2) {
		t.Fatalf("XLSX export is not deterministic: sha1=%s sha2=%s", sha1, sha2)
	}

	manifest, inner, sheet, rawSheetXML := openXLSXFromOuterZip(t, zip1)
	if manifest.RowCount != 3 || manifest.Truncated {
		t.Fatalf("unexpected manifest counts: %+v", manifest)
	}
	if strings.Contains(rawSheetXML, "<f") {
		t.Fatalf("sheet1.xml must NEVER emit <f> formula elements: %s", rawSheetXML)
	}
	// Verify deterministic inner ZIP timestamp truncation to 2-second DOS boundary.
	wantMod := now.UTC().Truncate(2 * time.Second)
	for _, f := range inner.File {
		if !f.Modified.Equal(wantMod) {
			t.Fatalf("inner file %q modified=%v want=%v", f.Name, f.Modified, wantMod)
		}
	}
	// Verify frozen header pane and autoFilter range A1:G4.
	if len(sheet.SheetViews) != 1 || sheet.SheetViews[0].Pane == nil ||
		sheet.SheetViews[0].Pane.YSplit != 1 || sheet.SheetViews[0].Pane.TopLeftCell != "A2" || sheet.SheetViews[0].Pane.State != "frozen" {
		t.Fatalf("missing frozen header pane: %+v", sheet.SheetViews)
	}
	if sheet.AutoFilter == nil || sheet.AutoFilter.Ref != "A1:G4" {
		t.Fatalf("autoFilter = %+v, want A1:G4", sheet.AutoFilter)
	}
	if len(sheet.Rows) != 4 {
		t.Fatalf("rows = %d, want 4 (header + 3 data rows)", len(sheet.Rows))
	}

	// Header row checks (neutralized =bad_header, bold style s="1").
	header := sheet.Rows[0]
	if header.R != 1 || len(header.Cells) != 7 {
		t.Fatalf("unexpected header row: %+v", header)
	}
	if header.Cells[3].S != "1" || header.Cells[3].T != "inlineStr" || header.Cells[3].Text == nil || *header.Cells[3].Text != "'=bad_header" {
		t.Fatalf("header formula neutralization failed: %+v", header.Cells[3])
	}

	// Data row 1 checks.
	r1 := sheet.Rows[1]
	if r1.R != 2 || len(r1.Cells) != 7 {
		t.Fatalf("unexpected row 1: %+v", r1)
	}
	// A2 = 42 numeric
	if r1.Cells[0].R != "A2" || r1.Cells[0].T != "n" || r1.Cells[0].V == nil || *r1.Cells[0].V != "42" {
		t.Fatalf("A2 numeric mismatch: %+v", r1.Cells[0])
	}
	// B2 = 9007199254740993 (>15 digits -> lossless inlineStr)
	if r1.Cells[1].R != "B2" || r1.Cells[1].T != "inlineStr" || r1.Cells[1].Text == nil || *r1.Cells[1].Text != "9007199254740993" {
		t.Fatalf("B2 64-bit integer losslessness failed: %+v", r1.Cells[1])
	}
	// C2 = -123.45 numeric
	if r1.Cells[2].R != "C2" || r1.Cells[2].T != "n" || r1.Cells[2].V == nil || *r1.Cells[2].V != "-123.45" {
		t.Fatalf("C2 negative decimal mismatch: %+v", r1.Cells[2])
	}
	// D2 = neutralized formula
	if r1.Cells[3].R != "D2" || r1.Cells[3].T != "inlineStr" || r1.Cells[3].Text == nil || *r1.Cells[3].Text != `'=HYPERLINK("http://evil.test","click")` {
		t.Fatalf("D2 formula neutralization failed: %+v", r1.Cells[3])
	}
	// E2 = 00123 preserved as inlineStr
	if r1.Cells[4].R != "E2" || r1.Cells[4].T != "inlineStr" || r1.Cells[4].Text == nil || *r1.Cells[4].Text != "00123" {
		t.Fatalf("E2 leading-zero string failed: %+v", r1.Cells[4])
	}
	// F2 = [MASKED] even though colNumeric[5] was true!
	if r1.Cells[5].R != "F2" || r1.Cells[5].T != "inlineStr" || r1.Cells[5].Text == nil || *r1.Cells[5].Text != "[MASKED]" {
		t.Fatalf("F2 masked cell failed: %+v", r1.Cells[5])
	}
	// G2 = XML 1.0 control chars stripped, valid \t/\n/UTF-8 preserved
	wantNotes := "ok\tline1\nline2 & <tag> 中文"
	if r1.Cells[6].R != "G2" || r1.Cells[6].T != "inlineStr" || r1.Cells[6].Text == nil || *r1.Cells[6].Text != wantNotes {
		t.Fatalf("G2 XML control char sanitization failed: got %q want %q", xlsxDeref(r1.Cells[6].Text), wantNotes)
	}

	// Data row 2 checks: NULL omitted at F3, leading \x00 formula neutralized at D3, 15-digit numeric C3, 16-digit inlineStr B3.
	r2 := sheet.Rows[2]
	if r2.R != 3 || len(r2.Cells) != 6 {
		t.Fatalf("row 2 cell count = %d, want 6 (F3 NULL omitted): %+v", len(r2.Cells), r2.Cells)
	}
	if r2.Cells[0].T != "n" || xlsxDeref(r2.Cells[0].V) != "0" {
		t.Fatalf("A3 zero numeric failed: %+v", r2.Cells[0])
	}
	if r2.Cells[1].T != "inlineStr" || xlsxDeref(r2.Cells[1].Text) != "1000000000000000" {
		t.Fatalf("B3 16-digit inlineStr failed: %+v", r2.Cells[1])
	}
	if r2.Cells[2].T != "n" || xlsxDeref(r2.Cells[2].V) != "999999999999999" {
		t.Fatalf("C3 15-digit numeric failed: %+v", r2.Cells[2])
	}
	if r2.Cells[3].T != "inlineStr" || xlsxDeref(r2.Cells[3].Text) != `'=CMD|' /C calc'!A0` {
		t.Fatalf("D3 control-char-prefixed formula neutralization failed: %q", xlsxDeref(r2.Cells[3].Text))
	}
	if r2.Cells[4].R != "E3" || r2.Cells[4].T != "inlineStr" || xlsxDeref(r2.Cells[4].Text) != "42" {
		t.Fatalf("E3 string-column digits must remain inlineStr: %+v", r2.Cells[4])
	}
	if r2.Cells[5].R != "G3" || r2.Cells[5].T != "inlineStr" || xlsxDeref(r2.Cells[5].Text) != "'  +SUM(A1:A2)" {
		t.Fatalf("G3 whitespace-prefixed formula neutralization failed: %+v", r2.Cells[5])
	}

	// Data row 3 checks: all NULL -> 0 <c> elements.
	r3 := sheet.Rows[3]
	if r3.R != 4 || len(r3.Cells) != 0 {
		t.Fatalf("row 3 all-NULL should omit all <c> elements: %+v", r3)
	}
}

func TestExportArchiveBuilder_XLSXWideColumnsAndZeroRows(t *testing.T) {
	// Verify column name encoding A..Z, AA..CV (100 columns) and zero-row autoFilter.
	cases := map[int]string{
		1: "A", 26: "Z", 27: "AA", 28: "AB", 52: "AZ", 53: "BA", 100: "CV", 702: "ZZ", 703: "AAA",
	}
	for idx, want := range cases {
		if got := excelColumnName(idx); got != want {
			t.Fatalf("excelColumnName(%d) = %q, want %q", idx, got, want)
		}
	}

	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cols := make([]string, 100)
	for i := range cols {
		cols[i] = fmt.Sprintf("col_%d", i+1)
	}
	ticket := model.DataExportTicket{
		ID: 100, TargetResourceID: 22, Engine: model.DataExportEnginePostgreSQL,
		DatabaseName: "analytics", SchemaName: "public",
		StatementSHA256: strings.Repeat("c", 64), SpecSHA256: strings.Repeat("d", 64),
		Format: model.DataExportFormatXLSX, MaxRows: 50,
		MaskingMode: model.DataExportMaskingModeRedactMasked, RequesterUserID: 7,
	}
	b, err := newExportArchiveBuilder(ticket, cols, nil, now, model.MaxDataExportArchiveBytes)
	if err != nil {
		t.Fatalf("newExportArchiveBuilder: %v", err)
	}
	zipBytes, _, err := b.Finish(0, false)
	if err != nil {
		t.Fatalf("Finish(0): %v", err)
	}
	_, _, sheet, _ := openXLSXFromOuterZip(t, zipBytes)
	if sheet.AutoFilter == nil || sheet.AutoFilter.Ref != "A1:CV1" {
		t.Fatalf("zero-row wide autoFilter = %+v, want A1:CV1", sheet.AutoFilter)
	}
	if len(sheet.Rows) != 1 || len(sheet.Rows[0].Cells) != 100 || sheet.Rows[0].Cells[26].R != "AA1" || sheet.Rows[0].Cells[99].R != "CV1" {
		t.Fatalf("wide header cells invalid: len=%d col27=%s col100=%s", len(sheet.Rows[0].Cells), sheet.Rows[0].Cells[26].R, sheet.Rows[0].Cells[99].R)
	}
}

func TestExportArchiveBuilder_XLSXSizeLimitEnforced(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	ticket := model.DataExportTicket{
		ID: 101, TargetResourceID: 22, Engine: model.DataExportEngineMySQL,
		DatabaseName: "shop_demo", StatementSHA256: strings.Repeat("e", 64),
		SpecSHA256: strings.Repeat("f", 64), Format: model.DataExportFormatXLSX,
		MaxRows: 1000, MaskingMode: model.DataExportMaskingModeRedactMasked, RequesterUserID: 7,
	}
	// Tiny cap forces ErrDataExportTooLarge during streaming or finalization.
	b, err := newExportArchiveBuilder(ticket, []string{"payload"}, nil, now, 1024)
	if err != nil {
		if !errors.Is(err, ErrDataExportTooLarge) {
			t.Fatalf("expected ErrDataExportTooLarge on tiny header cap, got %v", err)
		}
		return
	}
	var hitLimit bool
	for i := 0; i < 200; i++ {
		// Incompressible-ish distinct text per row so deflate exceeds 1 KiB.
		s := fmt.Sprintf("row-%04d-%x", i, sha256.Sum256([]byte(fmt.Sprintf("seed-%d", i))))
		if err := b.WriteRow([]*string{&s}); err != nil {
			if errors.Is(err, ErrDataExportTooLarge) {
				hitLimit = true
				break
			}
			t.Fatalf("unexpected WriteRow error: %v", err)
		}
	}
	if !hitLimit {
		if _, _, err := b.Finish(200, false); !errors.Is(err, ErrDataExportTooLarge) {
			t.Fatalf("expected ErrDataExportTooLarge on Finish, got %v", err)
		}
	}
}

func TestExportArchiveBuilder_XLSXExcelCellTextLimit(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	buildSingleCell := func(format string, header string, value string) ([]byte, error) {
		ticket := model.DataExportTicket{
			ID: 102, TargetResourceID: 22, Engine: model.DataExportEngineMySQL,
			DatabaseName: "shop_demo", StatementSHA256: strings.Repeat("a", 64),
			SpecSHA256: strings.Repeat("b", 64), Format: format,
			MaxRows: 10, MaskingMode: model.DataExportMaskingModeRedactMasked, RequesterUserID: 7,
		}
		b, err := newExportArchiveBuilder(ticket, []string{header}, nil, now, model.MaxDataExportArchiveBytes)
		if err != nil {
			return nil, err
		}
		if err := b.WriteRow([]*string{&value}); err != nil {
			return nil, err
		}
		out, _, err := b.Finish(1, false)
		return out, err
	}

	// 1. Exactly 32,767 ASCII characters passes and round-trips intact.
	ascii32767 := strings.Repeat("a", 32767)
	out, err := buildSingleCell(model.DataExportFormatXLSX, "text", ascii32767)
	if err != nil {
		t.Fatalf("32767 ASCII XLSX failed: %v", err)
	}
	_, _, sheet, _ := openXLSXFromOuterZip(t, out)
	if got := xlsxDeref(sheet.Rows[1].Cells[0].Text); len(got) != 32767 {
		t.Fatalf("32767 ASCII cell len = %d, want 32767", len(got))
	}

	// 2. 32,768 ASCII characters fails immediately with ErrDataExportTooLarge.
	ascii32768 := strings.Repeat("a", 32768)
	if _, err := buildSingleCell(model.DataExportFormatXLSX, "text", ascii32768); !errors.Is(err, ErrDataExportTooLarge) {
		t.Fatalf("32768 ASCII XLSX err = %v, want ErrDataExportTooLarge", err)
	}

	// 3. 32,767 ASCII starting with '=' becomes 32,768 after NeutralizeCSVFormula adds leading '\'' -> fails.
	formula32767 := "=" + strings.Repeat("a", 32766)
	if _, err := buildSingleCell(model.DataExportFormatXLSX, "text", formula32767); !errors.Is(err, ErrDataExportTooLarge) {
		t.Fatalf("32767 formula XLSX err = %v, want ErrDataExportTooLarge", err)
	}

	// 4. XML-invalid leading control char stripped before length check: "\x00" + 32,767 'a's -> 32,767 -> passes.
	if _, err := buildSingleCell(model.DataExportFormatXLSX, "text", "\x00"+ascii32767); err != nil {
		t.Fatalf("stripped control char + 32767 ASCII XLSX failed: %v", err)
	}

	// 5. Supplementary emoji surrogate pairs (U+1F600 = 2 UTF-16 code units each):
	//    16,383 emojis + 'a' = 32,767 UTF-16 units (pass);
	//    16,384 emojis = 32,768 UTF-16 units despite 16,384 runes (fail);
	//    '=' + 16,383 emojis = 1 (apostrophe) + 1 ('=') + 32,766 = 32,768 UTF-16 units (fail).
	emoji16383 := strings.Repeat("😀", 16383)
	if _, err := buildSingleCell(model.DataExportFormatXLSX, "text", emoji16383+"a"); err != nil {
		t.Fatalf("32767 UTF-16 emoji XLSX failed: %v", err)
	}
	if _, err := buildSingleCell(model.DataExportFormatXLSX, "text", strings.Repeat("😀", 16384)); !errors.Is(err, ErrDataExportTooLarge) {
		t.Fatalf("32768 UTF-16 emoji XLSX err = %v, want ErrDataExportTooLarge", err)
	}
	if _, err := buildSingleCell(model.DataExportFormatXLSX, "text", "="+emoji16383); !errors.Is(err, ErrDataExportTooLarge) {
		t.Fatalf("32768 UTF-16 formula+emoji XLSX err = %v, want ErrDataExportTooLarge", err)
	}

	// 6. Oversized header cell also fails with ErrDataExportTooLarge.
	if _, err := buildSingleCell(model.DataExportFormatXLSX, ascii32768, "ok"); !errors.Is(err, ErrDataExportTooLarge) {
		t.Fatalf("32768 header XLSX err = %v, want ErrDataExportTooLarge", err)
	}

	// 7. CSV and NDJSON exports remain unchanged for 32,768-char text values.
	for _, format := range []string{model.DataExportFormatCSV, model.DataExportFormatJSON} {
		if _, err := buildSingleCell(format, "text", ascii32768); err != nil {
			t.Fatalf("%s export unexpectedly rejected 32768-char text: %v", format, err)
		}
	}
}

func xlsxDeref(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}
