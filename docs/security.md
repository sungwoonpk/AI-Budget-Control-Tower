# Security notes

What the product defends against, how, and where the test is. Anything not listed is not defended yet.

| Threat | Defense | Test |
|---|---|---|
| One organization reading another's data | row level security, a non-superuser application role, composite foreign keys | `TestRowLevelSecurityKeepsOrganizationsApart` |
| The application role loosening its own limits | it cannot alter tables, policies or triggers, create roles, or write `organizations` and `tools` | `TestTheApplicationRoleCannotTouchTheSchemaOrOtherRoles` |
| Learning which emails are members | one answer and background work for every address | `TestUnknownEmailsAreIndistinguishable` |
| Guessing or replaying a sign-in link | 256-bit random token, only its hash stored, one use, 15 minutes, five requests an hour per member | `TestEmailLinkSignsInOnce`, `TestLinkRefusals` |
| A mail scanner using the link up | the link opens a button page; signing in is a `POST` | `TestSignInWithAnEmailLink` |
| Another site pushing its own link into your browser (login CSRF) | the post must carry the value the page set in a `SameSite=Strict` cookie | `TestSignInWithAnEmailLink` |
| Forged or replayed single sign-on | PKCE, signed state cookie, state compared in constant time, nonce checked, `email_verified` required, no auto-provisioning | `TestOIDCRefusals`, `TestSingleSignOn` |
| Cross-site requests that change data | `X-CSRF-Token` per session, `Origin` check, JSON only | `TestStateChangesNeedTheCSRFToken` |
| Session theft from the database | only a hash of the session secret is stored | `TestSessionLifetime` |
| Stolen or forgotten sessions | 12 hour limit, 2 hour idle limit, sign-out, ended when the member is deactivated | `TestSessionLifetime`, `TestSessionEndsWhenTheMemberIsDeactivated` |
| An admin making themselves an owner | only an owner grants or revokes `owner` | `TestRolesCannotEscalate` |
| A scoped admin acting outside their subtree | every write checks the unit's subtree; a company-wide role needs a company-wide grant | `TestAScopedAdminStaysInTheirSubtree` |
| Losing the last owner | checked under an advisory lock | `TestMembersAndRoles` |
| Rewriting history | append-only trigger; a hash chain that shows any change | `TestAuditLogIsChainedAndAppendOnly` |
| Brute-forcing the sign-in endpoints | a per-address rate limit | `TestSignInEndpointsAreRateLimited` |
| Cross-site scripting through pages | `html/template` for every page, a strict content security policy, `nosniff`, no framing | `TestLinkPagesRefuseBadInput`, `TestResponsesCarrySecurityHeaders` |
| Mail header injection | addresses and headers are validated, subjects encoded | `TestFormatRefusesInjectionAndEncodesNonASCII` |
| Secrets in logs | the request log never records the query string, where links carry their token | by construction in `logRequests` |
| Prompts or code reaching storage | one allow-list per event and metric; whatever is not on it is dropped before the inbox; a test feeds every known content field and a field nobody has heard of | `TestOnlyAllowListedAttributesSurvive`, `TestDroppedReasonsNeverCarryTheSendersNames` |
| A source token leaking from the database | only a hash is stored; the token is shown once and never listed or logged | `TestToolsSourcesAndPricesOverHTTP` |
| Guessing source tokens | 256-bit secrets, a per-address limit on unknown tokens, one answer for unknown and revoked | `TestRefusals`, `TestSourcesAuthenticateAndRevoke` |
| A token used for another organization | the token carries its organization and the lookup runs inside it | `TestSourcesAuthenticateAndRevoke` |
| A small body that expands without limit | the limit applies after decompression | `TestDecodingLimitsAndEncodings` |
| A sender spreading records over years (a partition each) | a time window on receipt, and the database refuses partitions outside a range | `TestTimestampWindowAndPartitions` |
| One export counted twice | a key per record in the inbox, and a second one on usage records | `TestSecondGuardAgainstDoubleCounting` |
| Two people's identical counters collapsing into one | the sender is part of every record id | `TestTwoPeoplesIdenticalCountersAreTwoDataPoints` |
| A timestamp beyond int64 wrapping into the past | clamped, then refused by the window | `TestAnAbsurdTimestampDoesNotWrapIntoThePast` |
| Rewriting usage after the fact | the application role can insert usage records and change only `member_id` | `TestApplicationRoleCannotRewriteUsage` |
| One organization reading or writing another's usage | row level security on every ingest table | `TestOrganizationsSeeOnlyTheirOwnUsage` |
| Known vulnerable dependencies | `govulncheck` in CI | CI job `vuln` |

## What is not defended yet

- **The rate limit trusts the connection's address.** Behind a reverse proxy every request seems to come from the
  proxy, so the limit then applies to everyone together. Forwarded headers are not trusted, because a client can write
  them. A deployment behind a proxy needs a proxy-aware limit.
- **The audit chain lives in the database it protects.** Someone who can rewrite the whole table can rewrite the chain
  too. Publishing the latest hash somewhere else is planned for hardening.
- **Mail goes over plain SMTP** to a trusted relay (the mail catcher locally). Authenticated, encrypted delivery comes
  with the notification work in milestone 5.
- **The local stack is not hardened.** Its passwords are throwaway and written in the compose file.
- **The receiver speaks plain HTTP.** The bearer token crosses the network as it is; terminate TLS in front of it.
- **The Gemini CLI mapping is unverified.** Its field names come from the documentation; until a real capture exists a
  field it sends under another name is silently not used, never stored.
- **The OTLP rate limits are in memory**, per process, and keyed by the connection's address like the sign-in limit.
- **No SAML, no SCIM** (milestone 10).

## Reporting

This is a personal project that is not deployed anywhere. If you read the code and find a hole, open an issue.
