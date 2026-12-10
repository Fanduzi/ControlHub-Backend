package service

import (
	"context"
	"slices"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

type rawPGPlanNode struct {
	nodeType        string
	schema          string
	relation        string
	indexName       string
	underBitmapHeap bool
}

func collectRawPGPlanNodes(tree interface{}, underBitmapHeap bool, out *[]rawPGPlanNode) {
	switch v := tree.(type) {
	case []interface{}:
		for _, item := range v {
			collectRawPGPlanNodes(item, underBitmapHeap, out)
		}
	case map[string]interface{}:
		if plan, ok := v["Plan"]; ok {
			collectRawPGPlanNodes(plan, underBitmapHeap, out)
		}
		nodeType, _ := v["Node Type"].(string)
		rel, _ := v["Relation Name"].(string)
		schema, _ := v["Schema"].(string)
		idx, _ := v["Index Name"].(string)
		if nodeType != "" || rel != "" || idx != "" {
			*out = append(*out, rawPGPlanNode{
				nodeType:        nodeType,
				schema:          schema,
				relation:        rel,
				indexName:       idx,
				underBitmapHeap: underBitmapHeap,
			})
		}
		childUnderBitmap := underBitmapHeap && (nodeType == "BitmapAnd" || nodeType == "BitmapOr")
		if nodeType == "Bitmap Heap Scan" && rel != "" && schema != "" {
			childUnderBitmap = true
		}
		if plans, ok := v["Plans"]; ok {
			collectRawPGPlanNodes(plans, childUnderBitmap, out)
		}
	}
}

func (s *QueryExplainService) verifyPGPersonalExplainPlan(
	ctx context.Context,
	targetID uint64,
	database string,
	raw ExplainRawPlan,
	nodes []model.ExplainNode,
	approvedBySchema map[string]map[string]bool,
	cteNames map[string]bool,
) (model.ExplainAuditOutcome, error) {
	var rawNodes []rawPGPlanNode
	collectRawPGPlanNodes(raw.Tree(), false, &rawNodes)
	extraBySchema := make(map[string][]string)
	extraSeen := make(map[string]map[string]bool)
	verifiedRelations := make(map[string]bool)
	for _, rn := range rawNodes {
		if rn.relation == "" && pgNodeRequiresVerifiedRelation(rn.nodeType) {
			return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
		if rn.relation != "" {
			if rn.schema == "" {
				return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
			if slices.Contains(pgExcludedSchemas(), rn.schema) || strings.HasPrefix(rn.schema, "pg_") {
				return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
			if approvedBySchema[rn.schema][rn.relation] {
				verifiedRelations[rn.relation] = true
				continue
			}
			if extraSeen[rn.schema] == nil {
				extraSeen[rn.schema] = make(map[string]bool)
			}
			if !extraSeen[rn.schema][rn.relation] {
				extraSeen[rn.schema][rn.relation] = true
				extraBySchema[rn.schema] = append(extraBySchema[rn.schema], rn.relation)
			}
			continue
		}
		if rn.indexName != "" {
			if !(rn.nodeType == "Bitmap Index Scan" && rn.underBitmapHeap) {
				return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
		}
	}
	for schema, objects := range extraBySchema {
		approved, err := s.personalAudit.ApprovedPersonalObjects(ctx, targetID, database, schema, objects)
		if err != nil {
			return model.ExplainAuditError, ErrQueryBackendFailure
		}
		for _, obj := range objects {
			if !approved[obj] {
				return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
			verifiedRelations[obj] = true
		}
	}
	nodesByID := make(map[string]model.ExplainNode, len(nodes))
	for _, node := range nodes {
		nodesByID[node.ID] = node
	}
	for _, node := range nodes {
		if node.Index != "" && node.Relation == "" {
			if !isUnderVerifiedBitmapHeap(node, nodesByID, verifiedRelations) {
				return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
			continue
		}
		if node.Relation == "" {
			continue
		}
		if verifiedRelations[node.Relation] {
			continue
		}
		if cteNames[node.Relation] && node.Index == "" {
			continue
		}
		return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
	}
	return "", nil
}

func pgNodeRequiresVerifiedRelation(nodeType string) bool {
	switch nodeType {
	case "Seq Scan",
		"Index Scan",
		"Index Only Scan",
		"Bitmap Heap Scan",
		"Tid Scan",
		"Tid Range Scan",
		"Sample Scan",
		"Foreign Scan",
		"Custom Scan",
		"Function Scan",
		"Table Function Scan",
		"Table Func Scan",
		"Named Tuplestore Scan":
		return true
	default:
		return false
	}
}

func isUnderVerifiedBitmapHeap(node model.ExplainNode, byID map[string]model.ExplainNode, verifiedRelations map[string]bool) bool {
	if node.Label != "Bitmap Index Scan" || node.ParentID == nil {
		return false
	}
	curID := *node.ParentID
	for depth := 0; depth < MaxExplainPlanDepth; depth++ {
		parent, ok := byID[curID]
		if !ok {
			return false
		}
		if parent.Label == "Bitmap Heap Scan" {
			return parent.Relation != "" && verifiedRelations[parent.Relation]
		}
		if (parent.Label == "BitmapAnd" || parent.Label == "BitmapOr") && parent.ParentID != nil {
			curID = *parent.ParentID
			continue
		}
		return false
	}
	return false
}
