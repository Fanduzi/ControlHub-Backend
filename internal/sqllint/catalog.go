package sqllint

// RuleCatalogEntry describes one rule in the closed 23-rule SQL audit catalog.
type RuleCatalogEntry struct {
	RuleCode            string
	Category            string
	Locked              bool
	DefaultEnabled      bool
	DefaultSeverity     string
	DefaultThresholdInt *int
	MinThresholdInt     *int
	MaxThresholdInt     *int
}

// RuleOverride represents one stored or caller-supplied policy override for a rule.
type RuleOverride struct {
	RuleCode     string
	Enabled      bool
	Severity     string
	ThresholdInt *int
}

// EffectiveRule is the resolved runtime configuration for a single rule.
type EffectiveRule struct {
	RuleCode     string
	Category     string
	Locked       bool
	Enabled      bool
	Severity     string
	ThresholdInt *int
	Overridden   bool
}

// EffectivePolicy holds the resolved runtime rules for LintWithPolicy and Tier A/B evaluation.
// A zero-value EffectivePolicy behaves identically to DefaultEffectivePolicy().
type EffectivePolicy struct {
	rules map[string]EffectiveRule
}

func intPtr(v int) *int {
	return &v
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

var builtinCatalogEntries = []RuleCatalogEntry{
	// Locked rules (cannot be disabled or downgraded below their locked default severity).
	{
		RuleCode:        RuleRCEFileExfil,
		Category:        CategorySecurity,
		Locked:          true,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityCritical,
	},
	{
		RuleCode:        RulePrivilegeEscalation,
		Category:        CategorySecurity,
		Locked:          true,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityCritical,
	},
	{
		RuleCode:        RuleSQLParseError,
		Category:        CategorySyntax,
		Locked:          true,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityHigh,
	},
	// Configurable existing 14 rules.
	{
		RuleCode:        RuleDestructiveDropDatabase,
		Category:        CategoryDestructive,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityCritical,
	},
	{
		RuleCode:        RuleDestructiveDropOrTruncate,
		Category:        CategoryDestructive,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityCritical,
	},
	{
		RuleCode:        RuleDMLMissingWhere,
		Category:        CategoryDestructive,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityCritical,
	},
	{
		RuleCode:        RuleDMLTautologyWhere,
		Category:        CategoryDestructive,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityCritical,
	},
	{
		RuleCode:        RuleDDLLockRisk,
		Category:        CategoryAvailability,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityHigh,
	},
	{
		RuleCode:        RuleMySQLExecutableComment,
		Category:        CategorySecurity,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityHigh,
	},
	{
		RuleCode:        RuleDynamicSQLOrDoBlock,
		Category:        CategorySecurity,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityHigh,
	},
	{
		RuleCode:        RuleMultiStatementDDLDMLMix,
		Category:        CategoryTransaction,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityHigh,
	},
	{
		RuleCode:            RuleLiveImpactHighRows,
		Category:            CategoryAvailability,
		DefaultEnabled:      true,
		DefaultSeverity:     SeverityHigh,
		DefaultThresholdInt: intPtr(100000),
		MinThresholdInt:     intPtr(1000),
		MaxThresholdInt:     intPtr(100000000),
	},
	{
		RuleCode:        RuleMultiStatementScript,
		Category:        CategoryTransaction,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityMedium,
	},
	{
		RuleCode:        RuleDDLDropColumnOrIndex,
		Category:        CategoryDestructive,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityMedium,
	},
	{
		RuleCode:        RuleDMLUnboundedBatch,
		Category:        CategoryAvailability,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityMedium,
	},
	{
		RuleCode:        RuleLiveTargetTableMissing,
		Category:        CategoryCompatibility,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityMedium,
	},
	{
		RuleCode:        RuleSelectStarOrMissingLimit,
		Category:        CategoryPerformance,
		DefaultEnabled:  true,
		DefaultSeverity: SeverityLow,
	},
	// 6 new DBA Schema Governance rules (disabled by default in built-in catalog for v1.13.1 backward compatibility).
	{
		RuleCode:        RuleDDLRequirePrimaryKey,
		Category:        CategorySchema,
		DefaultEnabled:  false,
		DefaultSeverity: SeverityHigh,
	},
	{
		RuleCode:        RuleDDLRequireTableComment,
		Category:        CategorySchema,
		DefaultEnabled:  false,
		DefaultSeverity: SeverityLow,
	},
	{
		RuleCode:        RuleDDLRequireColumnComment,
		Category:        CategorySchema,
		DefaultEnabled:  false,
		DefaultSeverity: SeverityLow,
	},
	{
		RuleCode:        RuleDDLRequireUTF8MB4,
		Category:        CategorySchema,
		DefaultEnabled:  false,
		DefaultSeverity: SeverityMedium,
	},
	{
		RuleCode:            RuleDDLMaxIndexesPerTable,
		Category:            CategoryPerformance,
		DefaultEnabled:      false,
		DefaultSeverity:     SeverityMedium,
		DefaultThresholdInt: intPtr(5),
		MinThresholdInt:     intPtr(1),
		MaxThresholdInt:     intPtr(64),
	},
	{
		RuleCode:        RuleDDLDisallowForeignKey,
		Category:        CategorySchema,
		DefaultEnabled:  false,
		DefaultSeverity: SeverityMedium,
	},
}

var builtinCatalogByCode = func() map[string]RuleCatalogEntry {
	m := make(map[string]RuleCatalogEntry, len(builtinCatalogEntries))
	for _, entry := range builtinCatalogEntries {
		m[entry.RuleCode] = entry
	}
	return m
}()

// BuiltinRuleCatalog returns a fresh copy of the closed 23-rule SQL audit catalog.
func BuiltinRuleCatalog() []RuleCatalogEntry {
	out := make([]RuleCatalogEntry, len(builtinCatalogEntries))
	for i, e := range builtinCatalogEntries {
		e.DefaultThresholdInt = cloneIntPtr(e.DefaultThresholdInt)
		e.MinThresholdInt = cloneIntPtr(e.MinThresholdInt)
		e.MaxThresholdInt = cloneIntPtr(e.MaxThresholdInt)
		out[i] = e
	}
	return out
}

// LookupRuleCatalog returns a deep-copied RuleCatalogEntry if code is in the closed catalog.
func LookupRuleCatalog(code string) (RuleCatalogEntry, bool) {
	e, ok := builtinCatalogByCode[code]
	if !ok {
		return RuleCatalogEntry{}, false
	}
	e.DefaultThresholdInt = cloneIntPtr(e.DefaultThresholdInt)
	e.MinThresholdInt = cloneIntPtr(e.MinThresholdInt)
	e.MaxThresholdInt = cloneIntPtr(e.MaxThresholdInt)
	return e, true
}

// IsValidSeverity reports whether sev is in the closed severity enum (low|medium|high|critical).
func IsValidSeverity(sev string) bool {
	switch sev {
	case SeverityLow, SeverityMedium, SeverityHigh, SeverityCritical:
		return true
	default:
		return false
	}
}

// DefaultEffectivePolicy returns the built-in default policy (100% backward compatible with v1.13.1).
func DefaultEffectivePolicy() EffectivePolicy {
	return BuildEffectivePolicy(nil, nil)
}

// BuildEffectivePolicy resolves builtin defaults -> globalOverrides -> envOverrides while
// enforcing locked-rule invariants (locked rules cannot be disabled or downgraded).
func BuildEffectivePolicy(globalOverrides, envOverrides []RuleOverride) EffectivePolicy {
	rules := make(map[string]EffectiveRule, len(builtinCatalogEntries))
	for _, entry := range builtinCatalogEntries {
		rules[entry.RuleCode] = EffectiveRule{
			RuleCode:     entry.RuleCode,
			Category:     entry.Category,
			Locked:       entry.Locked,
			Enabled:      entry.DefaultEnabled,
			Severity:     entry.DefaultSeverity,
			ThresholdInt: cloneIntPtr(entry.DefaultThresholdInt),
			Overridden:   false,
		}
	}

	applyLayer := func(layer []RuleOverride) {
		for _, ov := range layer {
			entry, ok := builtinCatalogByCode[ov.RuleCode]
			if !ok {
				continue
			}
			cur := rules[ov.RuleCode]
			if entry.Locked {
				cur.Enabled = true
				if IsValidSeverity(ov.Severity) && SeverityRank(ov.Severity) >= SeverityRank(entry.DefaultSeverity) {
					cur.Severity = ov.Severity
				} else {
					cur.Severity = entry.DefaultSeverity
				}
			} else {
				cur.Enabled = ov.Enabled
				if IsValidSeverity(ov.Severity) {
					cur.Severity = ov.Severity
				}
			}
			if entry.DefaultThresholdInt != nil && ov.ThresholdInt != nil {
				v := *ov.ThresholdInt
				if entry.MinThresholdInt != nil && v < *entry.MinThresholdInt {
					v = *entry.MinThresholdInt
				}
				if entry.MaxThresholdInt != nil && v > *entry.MaxThresholdInt {
					v = *entry.MaxThresholdInt
				}
				cur.ThresholdInt = intPtr(v)
			}
			cur.Overridden = true
			rules[ov.RuleCode] = cur
		}
	}

	applyLayer(globalOverrides)
	applyLayer(envOverrides)

	return EffectivePolicy{rules: rules}
}

// Rule returns the effective configuration for ruleCode, falling back to the built-in catalog.
func (p EffectivePolicy) Rule(code string) (EffectiveRule, bool) {
	if p.rules != nil {
		if r, ok := p.rules[code]; ok {
			r.ThresholdInt = cloneIntPtr(r.ThresholdInt)
			return r, true
		}
	}
	entry, ok := builtinCatalogByCode[code]
	if !ok {
		return EffectiveRule{}, false
	}
	return EffectiveRule{
		RuleCode:     entry.RuleCode,
		Category:     entry.Category,
		Locked:       entry.Locked,
		Enabled:      entry.DefaultEnabled,
		Severity:     entry.DefaultSeverity,
		ThresholdInt: cloneIntPtr(entry.DefaultThresholdInt),
		Overridden:   false,
	}, true
}

// IsEnabled reports whether ruleCode is enabled under p. Locked rules always return true.
func (p EffectivePolicy) IsEnabled(code string) bool {
	r, ok := p.Rule(code)
	if !ok {
		return true
	}
	if r.Locked {
		return true
	}
	return r.Enabled
}

// Threshold returns the effective integer threshold for threshold-configurable rules,
// or 0 if the rule has no threshold.
func (p EffectivePolicy) Threshold(code string) int {
	r, ok := p.Rule(code)
	if ok && r.ThresholdInt != nil {
		return *r.ThresholdInt
	}
	if entry, exists := builtinCatalogByCode[code]; exists && entry.DefaultThresholdInt != nil {
		return *entry.DefaultThresholdInt
	}
	return 0
}

// ApplyFindings enforces locked-rule invariants, filters out disabled non-locked rules,
// remaps finding severities to overridden policy severities, and recomputes RiskLevel
// and HasCriticalFindings via FinalizeFindings.
func (p EffectivePolicy) ApplyFindings(raw []Finding) (findings []Finding, riskLevel string, hasCritical bool, truncated bool) {
	if len(raw) == 0 {
		return []Finding{}, SeverityLow, false, false
	}
	filtered := make([]Finding, 0, len(raw))
	for _, f := range raw {
		entry, known := builtinCatalogByCode[f.RuleCode]
		if !known {
			filtered = append(filtered, f)
			continue
		}
		eff, _ := p.Rule(f.RuleCode)
		if entry.Locked {
			// Locked rules can never be disabled or downgraded below their locked default severity.
			minSev := entry.DefaultSeverity
			if eff.Overridden && IsValidSeverity(eff.Severity) && SeverityRank(eff.Severity) >= SeverityRank(minSev) {
				f.Severity = eff.Severity
			} else if SeverityRank(f.Severity) < SeverityRank(minSev) {
				f.Severity = minSev
			}
			filtered = append(filtered, f)
			continue
		}
		if !eff.Enabled {
			continue
		}
		if eff.Overridden && IsValidSeverity(eff.Severity) {
			f.Severity = eff.Severity
		}
		filtered = append(filtered, f)
	}
	return FinalizeFindings(filtered)
}
