# Personal tokens act for their owner

Accepted for the cross-engine personal query milestone. [#211](https://github.com/Fanduzi/ControlHub-Backend/issues/211)

A personally owned Machine Credential carries one scope, `governed-select`. Until
now that scope reached only MySQL, TiDB and an enabled PostgreSQL connection.
Redis, MongoDB and ClickHouse already shipped as approved non-production
worksheets, but their Run paths accepted only a human identity, and their
operator approval files are keyed by user id.

A personal token now acts **for its owner** on those three engines. The
authorization source does not change: the operator-owned approval file still
lists the users it allows, and the token is admitted only when its owner appears
there. Discovery follows the same rule — a target lists approved Redis keys,
MongoDB collections and fields, or a ClickHouse generation only when the owner
is approved.

Evidence does not change either. The execution row and its audit carry the
machine principal with no user column, so the record names the token that ran
the read, and the owner stays resolvable through the principal. A human session
and a token belonging to the same person are separate actors in evidence even
when they share one approval.

The widening is bounded:

- Only approved, non-production targets: the existing environment and
  production checks still run before any engine reads.
- Only read operations the worksheet already supports: bounded key reads, an
  index-backed `find`, and a single-table ClickHouse projection. No writes,
  administrative commands, or unapproved names.
- Only personally owned credentials. A service principal has no owner and is
  refused, so an approval file cannot be borrowed by a shared integration.
- MongoDB continuations bind the actor kind, principal and credential, including
  after credential rotation. ClickHouse generation identifies approved configuration
  and each call rechecks the current owner's approval.
- Quota accounting is unchanged: each admitted read charges the owner's call
  budget and settles the delivered rows.
