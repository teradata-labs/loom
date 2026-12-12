# Native FeedService — storage and operational contract

FeedService is an authenticated **generic foundational event log**, not the
Workbench approval/delegation authority. It does not enforce Workbench event
vocabulary, role/approval bindings, reference graphs, or a transactional
outbox. Do not use it for channel cutover until those requirements and desktop
acceptance are verified separately.

## Authentication and authorization

Configure the server's verified JWT authenticator. The API derives identity
from the verified subject; an anonymous fallback or caller-supplied user-ID
header is not authority. The SQLite implementation serializes write transactions
across database connections, checks ACLs at commit, and retries busy contention
with bounded backoff. A verified principal may atomically self-grant a previously
unreserved project. Only its manager can grant/revoke read or append rights;
manager self-demotion is rejected. Append access includes permission to register
evidence for that project. No RPC grants management rights to another principal.

## Migration 17 (from 15 or 16)

Migration 17 reserves all historical project IDs and preserves event and evidence
rows. Projects with exactly one existing manager retain their existing ACL.
A historical project with zero or multiple managers is **quarantined**: read,
append, evidence registration and ownership claims fail closed. An event author
is not automatically assumed to own a project.

To recover a quarantined project, a trusted database operator must verify the
intended owner's actual JWT subject out of band, stop the daemon, back up the
database, and use their approved database administration process to execute a
transaction that (1) confirms the project is quarantined, (2) removes or resets
the previous untrusted ACL, (3) grants the verified subject all three rights,
and (4) removes quarantine. For example, using bound parameters in an approved
SQLite admin client:

```sql
BEGIN IMMEDIATE;
UPDATE feed_project_acl SET can_read=0, can_append=0, can_manage=0
  WHERE project=:project AND EXISTS (SELECT 1 FROM feed_projects
    WHERE project=:project AND quarantined=1);
INSERT INTO feed_project_acl(project,principal,can_read,can_append,can_manage)
  SELECT :project,:verified_subject,1,1,1 FROM feed_projects
    WHERE project=:project AND quarantined=1
  ON CONFLICT(project,principal) DO UPDATE SET can_read=1, can_append=1, can_manage=1;
UPDATE feed_projects SET quarantined=0 WHERE project=:project AND quarantined=1;
COMMIT;
```

Verify the resulting single manager before restarting. This operation is
privileged provisioning, not a public self-service recovery RPC.

Evidence uniqueness is now `(project, evidence_id, version)`. Migration
preserves existing rows; new registration requires canonical lower-case SHA-256
of the exact UTF-8 JSON content string. Selectors are opaque, bounded strings;
references must match the registered selector exactly (empty means whole
artifact). Changed immutable content conflicts. Legacy rows with an invalid
digest cannot serve as evidence for new appends; register a new valid version.
Downgrade to a global evidence key fails rather than discarding duplicate IDs.

## Read, retry and discovery

Use the returned opaque cursor, never construct one from sequence numbers.
Cursors are authenticated with a persistent database-specific key and bound to
the JWT subject and project. Old unsigned cursors must be discarded: start
with an empty cursor after migration. A cursor from a different identity,
project, or independently created ledger is rejected. A replay has a stable
snapshot watermark; refreshing after its end discovers newly committed events.
The replay floor is 1, and successful reads identify the effective principal,
request ID and server build.

The HTTP gateway exposes the FeedService contract at `/openapi/feed.json` and
includes its operations in `/openapi.json`. When the gRPC listener uses TLS,
the gateway verifies its TLS certificate using configured trust material and
hostname validation; do not expose a plaintext public HTTP endpoint, use an
HTTPS reverse proxy or trusted loopback for the HTTP listener.

Audit entries are best-effort and use server-generated request IDs and stable
outcome codes. Internal database errors are logged server-side, not returned
to clients. A committed append is not rolled back solely because an audit
write failed. Exact-once external notification is out of scope.

## Harness assignment and completion workflow

The integrated backend supports independent harnesses through these existing
HTTP operations; the harnesses do not need to share a model provider or process.
Each uses its own verified JWT and saves its own returned cursor.

| Step | Operation | Recorded relationship |
|---|---|---|
| Coordinator assigns work | `POST /v1/feed:append` | `eventType: assignment`, task ID in `correlationId`, recipient and instructions in `payload` |
| Worker receives assignment | `GET /v1/feed/{project}` | Ordered events and the worker's opaque cursor |
| Worker reports progress | `POST /v1/feed:append` | `eventType: progress`, assignment ID in `parentEventId`, same `correlationId` |
| Worker records test/artifact evidence | `POST /v1/feed:register-evidence` | Immutable JSON content and SHA-256 of those exact UTF-8 bytes |
| Worker completes | `POST /v1/feed:append` | `eventType: completion`, assignment parent, evidence reference, result and commit references in `payload` |
| Coordinator receives result | `GET /v1/feed/{project}?cursor=...` | Its own saved cursor resumes after restart; the worker's cursor cannot substitute |

Use a stable, distinct idempotency key for each logical append and reuse that
key with the identical event when retrying an ambiguous response. The service
derives author identity and rejects caller-supplied author fields. Project ACLs
must already authorize each harness; this workflow does not grant authority to
perform actions described in a message.

`TestFeedHarnessAssignmentCompletionSurvivesRestart` exercises this entire
sequence through real TLS gRPC and HTTPS gateway servers, including distinct
JWT subjects, evidence registration, restart, completion retry, cursor polling
and denial of an unrelated principal. It uses isolated fixture data, not live
assignments or claims that a model or external harness executed work.

## Integration with native trajectories

Databases from `backend-stabilization` can already contain migration 18 while
missing feed migrations 15–17. The migrator repairs that specific known gap
using the original transactional migrations before validating applied versions.
Other missing migrations still fail closed. Upgrade tests cover no feed schema
and partially applied feed schemas, preserve the trajectory runtime identifier,
and verify that a repeated startup is idempotent.
