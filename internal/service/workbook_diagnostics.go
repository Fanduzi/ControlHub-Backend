package service

import "github.com/fan/controlhub/internal/model"

// InspectWorkbookEngineDiagnostics performs a strictly read-only configuration
// scan for the three governed workbook engines (redis, mongodb, clickhouse)
// without establishing network connections or holding lease locks.
func InspectWorkbookEngineDiagnostics(redisPath, mongoPath, chDir string) []model.WorkbookEngineDiagnostic {
	var redis *RedisWorksheet
	if redisPath != "" {
		redis = NewRedisWorksheet(redisPath, nil)
	}
	var mongo *MongoWorksheet
	if mongoPath != "" {
		mongo = NewMongoWorksheet(mongoPath, nil, "")
	}
	var ch *CHPreview
	if chDir != "" {
		ch = NewCHPreview(chDir, nil, nil)
		defer func() { _ = ch.Close() }()
	}
	return []model.WorkbookEngineDiagnostic{
		redis.Diagnostics(),
		mongo.Diagnostics(),
		ch.Diagnostics(),
	}
}
