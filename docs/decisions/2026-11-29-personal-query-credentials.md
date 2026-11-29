# Personal query credentials

Accepted for the non-production MCP milestone. [#188](https://github.com/Fanduzi/ControlHub-Backend/issues/188)

A signed-in user can own a Machine Principal with the single scope `governed-select`. A personal Machine Credential lasts 30 days by default and at most 90 days, matching the existing machine credential lifecycle. The operator must authenticate through a current human session to issue it. The fixed eight-hour lifetime for human Backend Bearer Credentials and Operator Sessions continues to apply. [Authentication hardening decision](2026-08-12-phase-38x-authentication-hardening-decisions.md)

Authentication reads the owner's current activity and authorization version. Disabling, re-enabling, or changing the role of an account advances that version, so old personal credentials stay invalid. Service principals retain their separate lifecycle. Executions identify the machine principal and its immutable owner can be looked up for attribution.

The ordinary server defaults to closed for personal issuance and authentication. The isolated fixture opens both for acceptance. Before enabling non-production installations, enforce cumulative owner budgets and the non-production target boundary on the server. [#189](https://github.com/Fanduzi/ControlHub-Backend/issues/189)
