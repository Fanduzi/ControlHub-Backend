package service

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// Excel cell text hard limit (UTF-16 code units, matching Excel specifications).
	xlsxMaxCellUTF16Units = 32767

	xlsxContentTypesXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
		`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
		`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>` +
		`<Default Extension="xml" ContentType="application/xml"/>` +
		`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
		`<Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>` +
		`<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>` +
		`</Types>`

	xlsxRootRelsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>` +
		`</Relationships>`

	xlsxWorkbookXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
		`<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">` +
		`<sheets><sheet name="Export" sheetId="1" r:id="rId1"/></sheets>` +
		`</workbook>`

	xlsxWorkbookRelsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>` +
		`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>` +
		`</Relationships>`

	// Minimal OOXML stylesheet: style 0 = default, style 1 = bold header with subtle fill and bottom border.
	// Note: OOXML requires fills[0]=none and fills[1]=gray125 before custom fills[2].
	xlsxStylesXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
		`<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` +
		`<fonts count="2">` +
		`<font><sz val="11"/><name val="Calibri"/></font>` +
		`<font><b/><sz val="11"/><name val="Calibri"/></font>` +
		`</fonts>` +
		`<fills count="3">` +
		`<fill><patternFill patternType="none"/></fill>` +
		`<fill><patternFill patternType="gray125"/></fill>` +
		`<fill><patternFill patternType="solid"><fgColor rgb="FFF1F5F9"/><bgColor indexed="64"/></patternFill></fill>` +
		`</fills>` +
		`<borders count="2">` +
		`<border><left/><right/><top/><bottom/><diagonal/></border>` +
		`<border><left/><right/><top/><bottom style="thin"><color rgb="FFCBD5E1"/></bottom><diagonal/></border>` +
		`</borders>` +
		`<cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs>` +
		`<cellXfs count="2">` +
		`<xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/>` +
		`<xf numFmtId="0" fontId="1" fillId="2" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>` +
		`</cellXfs>` +
		`<cellStyles count="1"><cellStyle name="Normal" xfId="0" builtinId="0"/></cellStyles>` +
		`</styleSheet>`
)

// xlsxStreamWriter streams a zero-dependency, deterministic OOXML (.xlsx)
// workbook directly into an io.Writer using only the Go standard library.
// It never emits formula (<f>) elements, strips XML 1.0 illegal control chars,
// applies NeutralizeCSVFormula to headers and inline strings, preserves SQL NULL
// as omitted <c> elements, and keeps >15-digit integers lossless as inlineStr.
type xlsxStreamWriter struct {
	zw          *zip.Writer
	sheetWriter io.Writer
	modTime     time.Time
	columns     []string
	colRefs     []string
	colMasked   []bool
	colNumeric  []bool
	rowNum      uint64
	rowBuf      bytes.Buffer
	closed      bool
}

func newXLSXStreamWriter(
	dst io.Writer,
	columns []string,
	colMasked []bool,
	colNumeric []bool,
	modTime time.Time,
) (*xlsxStreamWriter, error) {
	w := &xlsxStreamWriter{
		zw:         zip.NewWriter(dst),
		modTime:    modTime.UTC().Truncate(2 * time.Second),
		columns:    append([]string(nil), columns...),
		colRefs:    make([]string, len(columns)),
		colMasked:  append([]bool(nil), colMasked...),
		colNumeric: append([]bool(nil), colNumeric...),
	}
	for i := range columns {
		w.colRefs[i] = excelColumnName(i + 1)
	}

	staticEntries := []struct {
		name string
		body string
	}{
		{"[Content_Types].xml", xlsxContentTypesXML},
		{"_rels/.rels", xlsxRootRelsXML},
		{"xl/workbook.xml", xlsxWorkbookXML},
		{"xl/_rels/workbook.xml.rels", xlsxWorkbookRelsXML},
		{"xl/styles.xml", xlsxStylesXML},
	}
	for _, entry := range staticEntries {
		if err := w.writeStaticEntry(entry.name, entry.body); err != nil {
			_ = w.zw.Close()
			return nil, mapArchiveWriteErr(err)
		}
	}

	fh := &zip.FileHeader{
		Name:     "xl/worksheets/sheet1.xml",
		Method:   zip.Deflate,
		Modified: w.modTime,
	}
	fh.SetMode(0o644)
	sw, err := w.zw.CreateHeader(fh)
	if err != nil {
		_ = w.zw.Close()
		return nil, mapArchiveWriteErr(err)
	}
	w.sheetWriter = sw

	if err := w.writeSheetHeader(); err != nil {
		_ = w.zw.Close()
		return nil, mapArchiveWriteErr(err)
	}
	return w, nil
}

func (w *xlsxStreamWriter) writeStaticEntry(name, content string) error {
	fh := &zip.FileHeader{
		Name:     name,
		Method:   zip.Deflate,
		Modified: w.modTime,
	}
	fh.SetMode(0o644)
	ew, err := w.zw.CreateHeader(fh)
	if err != nil {
		return err
	}
	_, err = io.WriteString(ew, content)
	return err
}

func (w *xlsxStreamWriter) writeSheetHeader() error {
	w.rowBuf.Reset()
	w.rowBuf.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	w.rowBuf.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`)
	w.rowBuf.WriteString(`<sheetViews><sheetView tabSelected="1" workbookViewId="0"><pane ySplit="1" topLeftCell="A2" activePane="bottomLeft" state="frozen"/></sheetView></sheetViews>`)
	w.rowBuf.WriteString(`<sheetFormatPr defaultRowHeight="15"/>`)

	safeHeaders := make([]string, len(w.columns))
	if len(w.columns) > 0 {
		w.rowBuf.WriteString(`<cols>`)
		for i, col := range w.columns {
			safe := NeutralizeCSVFormula(sanitizeXML10String(col))
			if utf16CodeUnitLen(safe) > xlsxMaxCellUTF16Units {
				return ErrDataExportTooLarge
			}
			safeHeaders[i] = safe
			width := utf8.RuneCountInString(safe) + 4
			if width < 14 {
				width = 14
			}
			if width > 48 {
				width = 48
			}
			fmt.Fprintf(&w.rowBuf, `<col min="%d" max="%d" width="%d" customWidth="1"/>`, i+1, i+1, width)
		}
		w.rowBuf.WriteString(`</cols>`)
	}

	w.rowBuf.WriteString(`<sheetData>`)
	w.rowNum = 1
	w.rowBuf.WriteString(`<row r="1">`)
	for i, safe := range safeHeaders {
		fmt.Fprintf(&w.rowBuf, `<c r="%s1" s="1" t="inlineStr"><is><t xml:space="preserve">`, w.colRefs[i])
		if err := xml.EscapeText(&w.rowBuf, []byte(safe)); err != nil {
			return err
		}
		w.rowBuf.WriteString(`</t></is></c>`)
	}
	w.rowBuf.WriteString(`</row>`)
	_, err := w.sheetWriter.Write(w.rowBuf.Bytes())
	return err
}

func (w *xlsxStreamWriter) WriteRow(cells []*string, cellNumeric []bool) error {
	w.rowNum++
	rowStr := strconv.FormatUint(w.rowNum, 10)
	w.rowBuf.Reset()
	w.rowBuf.WriteString(`<row r="`)
	w.rowBuf.WriteString(rowStr)
	w.rowBuf.WriteString(`">`)
	for i := 0; i < len(w.columns); i++ {
		if i >= len(cells) || cells[i] == nil {
			continue // SQL NULL -> omit <c> element for true empty Excel cell
		}
		raw := *cells[i]
		isMasked := i < len(w.colMasked) && w.colMasked[i]
		isNumeric := (i < len(w.colNumeric) && w.colNumeric[i]) || (i < len(cellNumeric) && cellNumeric[i])
		if !isMasked && isNumeric && isSafeExcelNumber(raw) {
			w.rowBuf.WriteString(`<c r="`)
			w.rowBuf.WriteString(w.colRefs[i])
			w.rowBuf.WriteString(rowStr)
			w.rowBuf.WriteString(`" t="n"><v>`)
			w.rowBuf.WriteString(raw)
			w.rowBuf.WriteString(`</v></c>`)
			continue
		}
		// Strip illegal XML 1.0 control chars BEFORE NeutralizeCSVFormula so leading
		// control characters (e.g. "\x00=HYPERLINK(...)") cannot hide a formula trigger.
		safe := NeutralizeCSVFormula(sanitizeXML10String(raw))
		if utf16CodeUnitLen(safe) > xlsxMaxCellUTF16Units {
			return ErrDataExportTooLarge
		}
		w.rowBuf.WriteString(`<c r="`)
		w.rowBuf.WriteString(w.colRefs[i])
		w.rowBuf.WriteString(rowStr)
		w.rowBuf.WriteString(`" t="inlineStr"><is><t xml:space="preserve">`)
		if err := xml.EscapeText(&w.rowBuf, []byte(safe)); err != nil {
			return err
		}
		w.rowBuf.WriteString(`</t></is></c>`)
	}
	w.rowBuf.WriteString(`</row>`)
	_, err := w.sheetWriter.Write(w.rowBuf.Bytes())
	return mapArchiveWriteErr(err)
}

func (w *xlsxStreamWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	w.rowBuf.Reset()
	w.rowBuf.WriteString(`</sheetData>`)
	if len(w.columns) > 0 {
		lastCol := w.colRefs[len(w.columns)-1]
		fmt.Fprintf(&w.rowBuf, `<autoFilter ref="A1:%s%d"/>`, lastCol, w.rowNum)
	}
	w.rowBuf.WriteString(`</worksheet>`)
	if _, err := w.sheetWriter.Write(w.rowBuf.Bytes()); err != nil {
		_ = w.zw.Close()
		return mapArchiveWriteErr(err)
	}
	if err := w.zw.Close(); err != nil {
		return mapArchiveWriteErr(err)
	}
	return nil
}

// excelColumnName converts a 1-based column index to Excel's A..Z, AA..ZZ column letters.
func excelColumnName(col1Based int) string {
	if col1Based <= 0 {
		return "A"
	}
	var buf [8]byte
	pos := len(buf)
	n := col1Based
	for n > 0 {
		n--
		pos--
		buf[pos] = byte('A' + (n % 26))
		n /= 26
	}
	return string(buf[pos:])
}

// utf16CodeUnitLen counts the UTF-16 code units required to represent s.
// Supplementary Unicode runes (> U+FFFF) encode as a surrogate pair (2 units),
// matching Microsoft Excel's 32,767-character cell text limit.
func utf16CodeUnitLen(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// sanitizeXML10String strips characters illegal in XML 1.0 documents
// (0x00-0x08, 0x0B, 0x0C, 0x0E-0x1F, 0xFFFE, 0xFFFF, and surrogates).
func sanitizeXML10String(s string) string {
	if s == "" {
		return s
	}
	clean := true
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if isIllegalXML10ASCII(b) {
				clean = false
				break
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && size == 1) || !isValidXML10Rune(r) {
			clean = false
			break
		}
		i += size
	}
	if clean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		ch := s[i]
		if ch < utf8.RuneSelf {
			if !isIllegalXML10ASCII(ch) {
				b.WriteByte(ch)
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if isValidXML10Rune(r) {
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

func isIllegalXML10ASCII(b byte) bool {
	return b < 0x20 && b != '\t' && b != '\n' && b != '\r'
}

func isValidXML10Rune(r rune) bool {
	if r == '\t' || r == '\n' || r == '\r' {
		return true
	}
	if r >= 0x20 && r <= 0xD7FF {
		return true
	}
	if r >= 0xE000 && r <= 0xFFFD {
		return true
	}
	if r >= 0x10000 && r <= 0x10FFFF {
		return true
	}
	return false
}

// isSafeExcelNumber reports whether s is a canonical plain finite decimal number
// with at most 15 significant digits and no leading zeros (except "0" / "0.xxx"),
// so Excel stores it numerically without silently truncating >15-digit IDs.
func isSafeExcelNumber(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	neg := false
	mag := s
	if mag[0] == '-' {
		neg = true
		mag = mag[1:]
		if mag == "" {
			return false
		}
	}
	dotIdx := -1
	for i := 0; i < len(mag); i++ {
		ch := mag[i]
		if ch == '.' {
			if dotIdx >= 0 {
				return false
			}
			dotIdx = i
			continue
		}
		if ch < '0' || ch > '9' {
			return false
		}
	}
	intPart := mag
	if dotIdx >= 0 {
		intPart = mag[:dotIdx]
		fracPart := mag[dotIdx+1:]
		if intPart == "" || fracPart == "" {
			return false
		}
	}
	if len(intPart) > 1 && intPart[0] == '0' {
		return false
	}
	if len(intPart) > 15 {
		return false
	}
	firstNonZero := -1
	lastNonZero := -1
	digitIdx := 0
	for i := 0; i < len(mag); i++ {
		if mag[i] == '.' {
			continue
		}
		if mag[i] != '0' {
			if firstNonZero < 0 {
				firstNonZero = digitIdx
			}
			lastNonZero = digitIdx
		}
		digitIdx++
	}
	if firstNonZero < 0 {
		return !neg
	}
	if lastNonZero-firstNonZero+1 > 15 {
		return false
	}
	f, err := strconv.ParseFloat(s, 64)
	return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
}

func isMySQLNumericDatabaseType(dbType string) bool {
	switch strings.ToUpper(strings.TrimSpace(dbType)) {
	case "TINYINT", "SMALLINT", "MEDIUMINT", "INT", "INTEGER", "BIGINT",
		"UNSIGNED TINYINT", "UNSIGNED SMALLINT", "UNSIGNED MEDIUMINT", "UNSIGNED INT", "UNSIGNED INTEGER", "UNSIGNED BIGINT",
		"DECIMAL", "NEWDECIMAL", "NUMERIC", "FLOAT", "DOUBLE", "REAL", "YEAR":
		return true
	default:
		return false
	}
}

func isPGNumericOID(oid uint32) bool {
	switch oid {
	case 20, // int8
		21,   // int2
		23,   // int4
		700,  // float4
		701,  // float8
		1700: // numeric
		return true
	default:
		return false
	}
}

func isNativeGoNumeric(v any) bool {
	switch v.(type) {
	case int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64:
		return true
	default:
		return false
	}
}
