package model

// QueryConnectionTestResult reports the outcome of explicitly testing a saved
// query connection. The closed status vocabulary is safe to display or audit.
type QueryConnectionTestResult struct {
	Status string `json:"status"`
}
