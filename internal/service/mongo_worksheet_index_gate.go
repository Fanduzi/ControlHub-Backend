package service

import "go.mongodb.org/mongo-driver/v2/bson"

// ---- index gate -----------------------------------------------------------

// mongoIndexStages are the plan stages that constitute an index access path.
var mongoIndexStages = map[string]bool{
	"IXSCAN": true, "IDHACK": true, "RECORDID_FAST_PATH": true,
	"EXPRESS_IXSCAN": true, "EXPRESS_CLUSTERED_IXSCAN": true,
}

// mongoPlanWrappers are stages allowed to sit on top of the index access.
var mongoPlanWrappers = map[string]bool{
	"FETCH": true, "LIMIT": true, "SKIP": true, "SHARDING_FILTER": true,
	"PROJECTION_SIMPLE": true, "PROJECTION_DEFAULT": true, "PROJECTION_COVERED": true,
}

// mongoIndexGate walks queryPlanner.winningPlan and accepts only trees made
// of known wrappers around exactly one index access stage. Any other stage —
// COLLSCAN, SUBPLAN, OR, SORT, or something newer we do not model — fails
// closed.
func mongoIndexGate(out bson.M) (indexName string, ok bool) {
	planner := mongoDocM(out["queryPlanner"])
	if planner == nil {
		return "", false
	}
	plan := mongoDocM(planner["winningPlan"])
	if plan == nil {
		return "", false
	}
	indexes := 0
	for plan != nil {
		if inner := mongoDocM(plan["queryPlan"]); inner != nil && plan["stage"] == nil {
			plan = inner
			continue
		}
		stage, _ := plan["stage"].(string)
		switch {
		case mongoIndexStages[stage]:
			indexes++
			if name, _ := plan["indexName"].(string); indexName == "" {
				indexName = name
			}
		case mongoPlanWrappers[stage]:
		default:
			return "", false
		}
		var next bson.M
		if stage == "" || mongoPlanWrappers[stage] {
			if input := mongoDocM(plan["inputStage"]); input != nil {
				next = input
			} else if children, _ := plan["inputStages"].(bson.A); len(children) == 1 {
				next = mongoDocM(children[0])
			}
		}
		plan = next
	}
	return indexName, indexes == 1 && indexName != ""
}

// mongoAggregateIndexGate verifies that an explained aggregate pipeline starts
// with an approved index access plan (no COLLSCAN, SUBPLAN, or unindexed pre-group
// SORT) and contains only allowlisted post-cursor stages.
func mongoAggregateIndexGate(out bson.M, hasGroup, hasPostGroupSort bool) (indexName string, ok bool) {
	var planner bson.M
	var extraStages bson.A
	if stages, hasStages := out["stages"].(bson.A); hasStages {
		if len(stages) == 0 {
			return "", false
		}
		first := mongoDocM(stages[0])
		if first == nil || len(first) != 1 {
			return "", false
		}
		cursor := mongoDocM(first["$cursor"])
		if cursor == nil {
			return "", false
		}
		planner = mongoDocM(cursor["queryPlanner"])
		extraStages = stages[1:]
	} else {
		planner = mongoDocM(out["queryPlanner"])
	}
	if planner == nil {
		return "", false
	}
	plan := mongoDocM(planner["winningPlan"])
	if plan == nil {
		return "", false
	}
	indexes := 0
	seenGroupInPlan := false
	sawPostGroupSortInPlan := false
	for plan != nil {
		if inner := mongoDocM(plan["queryPlan"]); inner != nil && plan["stage"] == nil {
			plan = inner
			continue
		}
		stage, _ := plan["stage"].(string)
		walkChild := false
		switch {
		case mongoIndexStages[stage] || (hasGroup && stage == "COUNT_SCAN"):
			indexes++
			if name, _ := plan["indexName"].(string); indexName == "" {
				indexName = name
			}
		case mongoPlanWrappers[stage] || (hasGroup && stage == "COUNT"):
			walkChild = true
		case hasGroup && !seenGroupInPlan && stage == "GROUP":
			seenGroupInPlan = true
			walkChild = true
		case hasPostGroupSort && !seenGroupInPlan && !sawPostGroupSortInPlan && stage == "SORT":
			sawPostGroupSortInPlan = true
			walkChild = true
		default:
			return "", false
		}
		var next bson.M
		if walkChild {
			if input := mongoDocM(plan["inputStage"]); input != nil {
				next = input
			} else if children, _ := plan["inputStages"].(bson.A); len(children) == 1 {
				next = mongoDocM(children[0])
			}
		}
		plan = next
	}
	if indexes != 1 || indexName == "" {
		return "", false
	}
	if sawPostGroupSortInPlan && !seenGroupInPlan {
		return "", false
	}
	seenGroup := seenGroupInPlan
	for _, rawStage := range extraStages {
		st := mongoDocM(rawStage)
		if st == nil || len(st) != 1 {
			return "", false
		}
		for key := range st {
			switch key {
			case "$group":
				if !hasGroup || seenGroup {
					return "", false
				}
				seenGroup = true
			case "$sort":
				if !hasPostGroupSort || !seenGroup {
					return "", false
				}
			case "$project", "$limit":
			default:
				return "", false
			}
		}
	}
	return indexName, true
}
