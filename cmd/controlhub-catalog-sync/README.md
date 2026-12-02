# Git service catalog collector

`main.go` runs one scan, optionally fetching the Backend main branch, and sends its terminal result through the dedicated collector route. `git.go` reads and validates the bounded declaration blob at one committed revision. `git_test.go` verifies checkout isolation, failure classification and complete omissions.

[Setup, scheduling and verification](../../docs/git-service-catalog.md)
