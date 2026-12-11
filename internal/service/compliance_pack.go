package service

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// ErrComplianceExportTooLarge is returned when the generated deterministic ZIP
// exceeds model.MaxComplianceExportArchiveBytes (12 MiB) -> HTTP 413 compliance_export_too_large.
var ErrComplianceExportTooLarge = errors.New("compliance evidence pack exceeds 12 MiB archive size limit; narrow the date range or artifact selection")

// ComplianceArtifactPayload holds one rendered file ready for deterministic ZIP assembly.
type ComplianceArtifactPayload struct {
	Path         string
	Content      []byte
	RowCount     int
	TotalMatched int64
	Truncated    bool
}

// RenderComplianceCSV renders tabular evidence rows as RFC 4180 CSV with
// NeutralizeCSVFormula applied to every cell so spreadsheets cannot execute
// injected formulas (ADR-2 / C-W1-P0-8).
func RenderComplianceCSV(header []string, rows [][]string) ([]byte, error) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	if err := w.Write(header); err != nil {
		return nil, fmt.Errorf("write compliance csv header: %w", err)
	}
	for _, r := range rows {
		safe := make([]string, len(r))
		for i, cell := range r {
			safe[i] = NeutralizeCSVFormula(cell)
		}
		if err := w.Write(safe); err != nil {
			return nil, fmt.Errorf("write compliance csv row: %w", err)
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, fmt.Errorf("flush compliance csv: %w", err)
	}
	return buf.Bytes(), nil
}

// BuildComplianceEvidencePackZIP assembles a byte-for-byte deterministic ZIP
// archive with fixed UTC timestamps (generatedAt truncated to 2s DOS resolution),
// canonical lexicographical entry ordering, manifest.json written last with
// per-file SHA-256 digests + rootHash, and hard 12 MiB archive cap enforcement.
func BuildComplianceEvidencePackZIP(
	exportKey string,
	generatedAt time.Time,
	windowFrom time.Time,
	windowTo time.Time,
	actorUserID uint64,
	kmsProvider string,
	artifacts []ComplianceArtifactPayload,
	maxArchiveBytes int,
) (zipBytes []byte, manifest model.ComplianceEvidenceManifest, manifestSHA256 string, archiveSHA256 string, err error) {
	if maxArchiveBytes <= 0 {
		maxArchiveBytes = model.MaxComplianceExportArchiveBytes
	}
	// Copy and sort artifacts strictly by canonical path for deterministic output.
	sorted := make([]ComplianceArtifactPayload, len(artifacts))
	copy(sorted, artifacts)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Path < sorted[j].Path
	})

	modTime := generatedAt.UTC().Truncate(2 * time.Second)
	manifestFiles := make([]model.ComplianceManifestFile, 0, len(sorted))
	var rootLines strings.Builder

	var buf bytes.Buffer
	bw := &boundedArchiveWriter{buf: &buf, max: maxArchiveBytes}
	zw := zip.NewWriter(bw)

	for _, art := range sorted {
		sum := sha256.Sum256(art.Content)
		hexSum := hex.EncodeToString(sum[:])
		manifestFiles = append(manifestFiles, model.ComplianceManifestFile{
			Path:         art.Path,
			SHA256:       hexSum,
			Bytes:        int64(len(art.Content)),
			RowCount:     art.RowCount,
			TotalMatched: art.TotalMatched,
			Truncated:    art.Truncated,
		})
		rootLines.WriteString(art.Path)
		rootLines.WriteByte(':')
		rootLines.WriteString(hexSum)
		rootLines.WriteByte('\n')

		if err := writeDeterministicZIPEntry(zw, art.Path, art.Content, modTime); err != nil {
			_ = zw.Close()
			if errors.Is(err, ErrComplianceExportTooLarge) {
				return nil, model.ComplianceEvidenceManifest{}, "", "", ErrComplianceExportTooLarge
			}
			return nil, model.ComplianceEvidenceManifest{}, "", "", err
		}
	}

	rootSum := sha256.Sum256([]byte(rootLines.String()))
	manifest = model.ComplianceEvidenceManifest{
		ExportKey:        exportKey,
		SchemaVersion:    model.ComplianceEvidenceManifestSchemaVersion,
		GeneratedAt:      generatedAt.UTC(),
		From:             windowFrom.UTC(),
		To:               windowTo.UTC(),
		ExportedByUserID: actorUserID,
		KMSProvider:      kmsProvider,
		Files:            manifestFiles,
		RootHash:         hex.EncodeToString(rootSum[:]),
	}
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		_ = zw.Close()
		return nil, model.ComplianceEvidenceManifest{}, "", "", fmt.Errorf("marshal compliance manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')
	mSum := sha256.Sum256(manifestBytes)
	manifestSHA256 = hex.EncodeToString(mSum[:])

	if err := writeDeterministicZIPEntry(zw, "manifest.json", manifestBytes, modTime); err != nil {
		_ = zw.Close()
		if errors.Is(err, ErrComplianceExportTooLarge) {
			return nil, model.ComplianceEvidenceManifest{}, "", "", ErrComplianceExportTooLarge
		}
		return nil, model.ComplianceEvidenceManifest{}, "", "", err
	}
	if err := zw.Close(); err != nil {
		if errors.Is(err, ErrComplianceExportTooLarge) {
			return nil, model.ComplianceEvidenceManifest{}, "", "", ErrComplianceExportTooLarge
		}
		return nil, model.ComplianceEvidenceManifest{}, "", "", fmt.Errorf("finalize compliance zip archive: %w", err)
	}

	zipBytes = buf.Bytes()
	if len(zipBytes) > maxArchiveBytes {
		return nil, model.ComplianceEvidenceManifest{}, "", "", ErrComplianceExportTooLarge
	}
	aSum := sha256.Sum256(zipBytes)
	archiveSHA256 = hex.EncodeToString(aSum[:])
	return zipBytes, manifest, manifestSHA256, archiveSHA256, nil
}

// boundedArchiveWriter enforces the 12 MiB archive ceiling inline on every
// compressed write so oversized exports abort immediately without buffering
// unbounded bytes in memory.
type boundedArchiveWriter struct {
	buf *bytes.Buffer
	max int
}

func (w *boundedArchiveWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > w.max {
		return 0, ErrComplianceExportTooLarge
	}
	return w.buf.Write(p)
}

var _ io.Writer = (*boundedArchiveWriter)(nil)

func writeDeterministicZIPEntry(zw *zip.Writer, path string, data []byte, modTime time.Time) error {
	fh := &zip.FileHeader{
		Name:     path,
		Method:   zip.Deflate,
		Modified: modTime,
	}
	fh.SetMode(0o644)
	w, err := zw.CreateHeader(fh)
	if err != nil {
		return fmt.Errorf("create zip entry %s: %w", path, err)
	}
	if _, err := w.Write(data); err != nil {
		return fmt.Errorf("write zip entry %s: %w", path, err)
	}
	return nil
}
