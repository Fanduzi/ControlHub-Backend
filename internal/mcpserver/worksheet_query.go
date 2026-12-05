package mcpserver

import (
	"errors"
	"regexp"

	"github.com/google/uuid"

	"github.com/fan/controlhub/internal/model"
)

var mongoSnapshotPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]{43}$`)

func bindToolQuery(req *model.QueryExecuteRequest, in queryInput, target model.PersonalQueryTarget) error {
	if in.Database != "" && target.Engine != "postgresql" {
		return errors.New("database selection is for PostgreSQL only")
	}
	if in.Page != 0 || in.PageSize != 0 {
		if target.Engine != "mongodb" && target.Engine != "clickhouse" {
			return errors.New("page and pageSize require a MongoDB or ClickHouse target")
		}
		if model.ValidatePagination(in.Page, in.PageSize) != nil {
			return errors.New("specify a valid page and pageSize")
		}
		req.Pagination = &model.QueryExecutePaginationRequest{Page: in.Page, PageSize: in.PageSize}
	}
	if in.MongoSnapshot != "" && (target.Engine != "mongodb" || req.Pagination == nil || len(in.MongoSnapshot) > 256 || !mongoSnapshotPattern.MatchString(in.MongoSnapshot)) {
		return errors.New("invalid MongoDB snapshot")
	}
	if in.ClickHouseGeneration != "" && target.Engine != "clickhouse" {
		return errors.New("generation requires a ClickHouse target")
	}
	switch target.Engine {
	case "redis":
		req.MaxRows = 1
	case "mongodb":
		if req.Pagination != nil && (!target.MongoPaging || (in.Page > 1) != (in.MongoSnapshot != "")) {
			return errors.New("use the snapshot returned by the first page to continue a MongoDB query")
		}
		req.MongoSnapshot = in.MongoSnapshot
	case "clickhouse":
		if !generationPattern.MatchString(in.ClickHouseGeneration) || in.ClickHouseGeneration != target.ClickHouseGeneration {
			return errors.New("use the current ClickHouse generation from list_targets")
		}
		req.ClickHouseGeneration = in.ClickHouseGeneration
	case "mysql", "tidb", "postgresql":
		if target.Engine == "postgresql" {
			for _, c := range target.Connections {
				if in.Database == c.Database && c.DefaultSchema != "" {
					req.Database, req.Schema = c.Database, c.DefaultSchema
					break
				}
			}
			if req.Database == "" {
				return errors.New("select an available PostgreSQL database")
			}
		}
		key, err := uuid.NewRandom()
		if err != nil {
			return errors.New("could not identify the query attempt")
		}
		req.ClientExecutionID = key.String()
	}
	if req.ValidateShape() != nil {
		return errors.New("invalid query request")
	}
	return nil
}

func validToolPage(req model.QueryExecuteRequest, engine string, res wireResult) bool {
	actual := res.Pagination
	requested := req.Pagination
	if engine == "mongodb" && requested != nil {
		if len(res.MongoSnapshot) > 256 || !mongoSnapshotPattern.MatchString(res.MongoSnapshot) || (req.MongoSnapshot != "" && req.MongoSnapshot != res.MongoSnapshot) {
			return false
		}
	} else if res.MongoSnapshot != "" {
		return false
	}
	if actual == nil {
		return requested == nil && engine != "postgresql"
	}
	if actual.PageSize < 1 || actual.HasPreviousPage == nil || actual.HasNextPage == nil || len(res.Rows) > actual.PageSize {
		return false
	}
	if requested == nil {
		return (engine == "postgresql" || engine == "mysql" || engine == "tidb") && actual.Page == 1 && !*actual.HasPreviousPage
	}
	return actual.Page == requested.Page && actual.PageSize == requested.PageSize && *actual.HasPreviousPage == (requested.Page > 1)
}
