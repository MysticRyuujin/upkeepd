# Known issues

Source review dated 2026-09-06, against commit `ad41d9b` with a clean working
tree. The review covered authentication, API handlers, services, SQL,
scheduling, workers, calendar clients, frontend flows, and deployment scripts.
Generated database code was checked against its queries where relevant.
This is a source review with test runs, not a live Google or OIDC acceptance
test.

Always record the commit a review was taken against. An earlier edition of this
document was dated 2026-09-05 and described the tree as it was before commit
`7576ea5`. Most of its findings were already fixed by the time anyone read it,
which sent work at problems that no longer existed.

P1 means fix before release. P2 means a correctness issue with a narrower
trigger.

## P1 findings

None open.

## P2 findings

1. **`due_local` and `tzdb_version` have no drift detector.**
   The `due_local` column ([`localStamp`](../internal/service/occurrence_time.go))
   and the revision's `tzdb_version`
   ([schema](../internal/store/migrations/00001_schema.sql)) were both added so
   a time zone database update could be detected rather than silently shifting
   stored occurrences.
   Nothing compares a stored reading against a recomputed one, and nothing reads
   `tzdb_version` back at all, so a tzdb change still moves stored occurrences
   without saying so.
   The comments now describe that rather than promising the detector. Building
   it means deciding what to do when the answer is yes, which is a product
   question: reproject and move somebody's chores, or report and let them
   choose.

2. **An administrator's grant does not reach back into what it created.**
   Opening a household is time-boxed, but the effects of what is done inside it
   are not. Nothing an administrator creates during the window is removed when
   the window closes.
   Connecting an integration is refused for exactly that reason, so the gap is
   narrow. It is still worth naming: a grant bounds access, not consequences.

## Test gaps

These behaviours are correct in the source, and nothing would catch a
regression:

- The occurrence row lock in complete, skip and snooze.
- The sync cursor held back by an apply failure, on both the Calendar and the
  Tasks pull.
- The shared batch deadline in the job worker.

## Resolved

Each entry names the code that closed it and the test that holds it, so a later
reader can confirm rather than assume.

### Closed since the 2026-09-05 review

- **Completing a future fixed occurrence recreated it.** `project` reads
  `ResolvedDueInstants` and skips an instant the user already closed.
  `TestCompletingEarlyDoesNotReprojectTheSameDate`.
- **Concurrent occurrence actions overwrote a completed state.**
  `GetOccurrenceForUpdate` locks the row for complete, skip and snooze. No test.
- **Concurrent removals could leave no owner or administrator.**
  `LockHouseholdOwners` and `LockBootstrap` serialize the count and the write.
  `TestDeleteAccountRefusesSoleOwnerUnderRLS`, `TestLastOwnerCannotBeDemoted`.
- **Fixed schedules stopped gaining occurrences.** `TasksNeedingProjection` and
  `ExtendProjections` top up the window from the tick.
  `TestProjectionIsToppedUpAsTheHorizonApproaches`,
  `TestFreshlyProjectedTaskIsNotToppedUpAgain`.
- **Skip stopped advancing a completion-based task.**
  `LatestSkippedOccurrence` is read whether or not a completion exists.
  `TestSkipDoesNotAnchorTheSchedule`,
  `TestSkipAfterACompletionStillAdvancesTheSchedule`.
- **The completion response reported a distant next due date.**
  `NextDueOccurrence` sorts ascending with a limit of one.
  `TestCompleteReportsTheEarliestNextDue`.
- **Completion links changed on every feed or sync pass.** The secret is derived
  from the instance secret and the occurrence, so it is stable.
  `TestCompletionLinkIsStableAcrossRenders`.
- **Google sync advanced past failed local updates.** An apply failure blocks
  the cursor write on both pull paths. No test.
- **Import warnings could not recover from SQL errors.** Each fallible insert
  runs in a savepoint. `TestASavepointKeepsTheTransactionUsable`.
- **Queued jobs could outlive their lease.** The claim is capped to the
  concurrency limit and the whole batch shares one deadline. No test.
- **A queued reminder ignored a later snooze.** Snooze state and due time are
  rechecked immediately before delivery.
  `TestAQueuedReminderRespectsALaterChange`.
- **A transient OIDC discovery failure disabled SSO indefinitely.**
  `discoveryRetryAfter` bounds a cached failure, and success is still cached
  separately. `TestFailedDiscoveryIsRetriedAfterAWhile`,
  `TestSuccessfulDiscoveryStaysCached`.
- **Email verification was not bound to its address.** The token stores the
  destination and consumption compares it.
  `TestVerificationIsBoundToTheAddressItWasSentTo`.
- **Chunked requests lost optional JSON fields.** `decodeOptionalJSON` reads
  from the stream and treats an initial EOF as an absent body.
  `TestChunkedCompletionBodyIsRead`.
- **Task PATCH could not clear nullable fields.** The `optional[T]` wrapper
  distinguishes an explicit null from an omitted key.
  `TestTaskPatchClearsNullableFields`.
- **Deleting the sole owner of a household orphaned it.** The guard runs under
  `AsInstanceAdmin`. `TestDeleteAccountRefusesSoleOwnerUnderRLS`.
- **Docker dependency installation was not deterministic.** `npm ci` with no
  fallback. Held by CI.

### Closed since the 2026-09-06 review

- **The Google client could not be pointed at a fake server.** Its URLs live
  in `google.Endpoints`, and the service holds one, so a test can use a stub.
  `TestTombstonedItemsAreDeletedThroughTheirOwnAPI`,
  `TestUnchangedTaskIsNotSentAgain`.
- **A reminder job that ran out of attempts lost its reminder.** Its claim
  stayed unconfirmed, and the tick skipped any occurrence with a claim. The
  tick now skips only a confirmed or fresh claim, so a new job takes over the
  stale one. `TestAnAbandonedClaimIsSeenByTheTick`.

- **Whoever registered first owned the server.** `is_admin` was derived from
  the users table being empty, so on a public URL the administrator was
  decided by a race with strangers. It is passed to `CreateUser` explicitly
  now, and only the startup bootstrap passes true. That bootstrap keys on "no
  enabled administrator" rather than "no users", so it also recovers an
  instance whose last administrator was disabled or deleted.
  `TestRegistrationNeverGrantsAdmin`, `TestBootstrapCreatesAnAdministrator`,
  `TestBootstrapRecoversAnInstanceWhoseAdminWasDisabled`.

- **Every API token had full account access.** Scopes existed and were
  enforced, but the create form never sent any and an empty list meant
  everything, so every token issued could reach `/admin` and the
  account-security routes. Scopes are required now, at the handler and the
  service, and a token stored without them reads as read and write.
  `TestAPITokenRequiresAScope`, `TestStoredUnscopedTokenIsReadAndWrite`.

- **Anyone who found the URL could create an account**, through the form or
  through SSO against a public issuer. Registration has a policy now, invite
  by default, applied to both paths. An invitation registers and joins in one
  transaction, so a link cannot be spent twice.
  `TestInviteOnlyRefusesRegistrationWithoutOne`,
  `TestInviteIsSpentByTheRegistrationThatUsedIt`,
  `TestFailedRegistrationLeavesNoAccount`.

- **Importing an export was a second, unguarded way to create a household.**
  `transfer.Import` builds the household and its owner directly, so gating
  only `POST /households` would have left it open.
  `TestHouseholdCreationCanBeLimitedToAdmins`.

- **A signed-in user could not change their password.** Only the emailed reset
  could set one, which strands an account whose mailbox is unreachable and
  left `credentials.must_change` written but never read.
  `POST /auth/password/change` spares the caller's own session, so a forced
  change does not sign you out as you complete it.
  `TestChangePasswordKeepsTheCallerSignedIn`.

- **Every chore appeared twice in Google Calendar.** An account now chooses
  events, tasks, or both. Narrowing retires what the dropped surface already
  wrote, so turning tasks off removes them rather than abandoning them in
  somebody's list. `TestNarrowingSurfacesRetiresTheOneDropped`,
  `TestWideningBeyondTheGrantedScopesIsRefused`.

- **Any signed-in user could replace the instance Google OAuth client.**
  `PUT /integrations/google` had no authorisation beyond a session, while the
  mail relay and single sign-on both sit behind `requireAdmin`. A member of any
  household could point the instance at a client they controlled and collect the
  next household's calendar authorisation. Found by trying to configure it.
  `TestOnlyAnAdministratorSetsTheGoogleClient`.
- **No administrator could rotate those credentials.** Whoever wrote the row
  first kept it, which was standing in for the missing check above and left an
  instance unable to replace a leaked secret. The gate replaces the rule.
  `TestGoogleCredentialsNeedAnAdministrator`.

- **A break-glass grant could mint a calendar feed.** The URL is the credential
  and a private feed carries completion links, so one made during the window
  outlived it entirely. Refused, like the integration routes.
  `TestGrantDoesNotCoverWhatOutlivesIt`.
- **A grant overwrote a real membership below owner.** An administrator who
  genuinely belonged to a household lost their own member routes the moment they
  opened it. Real membership and granted authority are tracked apart.
  `TestAGrantDoesNotDisturbRealMembership`.
- **Expired grants were never swept.** Wired into the prune job, which its query
  comment already claimed. `TestPruneSweepsExpiredAdminGrants`.
- **A household scope could forge an administration audit entry.** The
  instance-wide view keys on `by_instance_admin`, and the policy now refuses to
  let anything but administration set it.
  `TestAHouseholdCannotForgeAnAdminAuditEntry`.
- **Accepting an invitation lost its admin token scope** when the URL-substring
  check went, so a write-scoped token could add itself to a household.
  `TestSensitiveRoutesNeedAnAdminScopedToken`.
- **A replayed completion link still reported no next due date.** The fix landed
  in `Tasks.Complete`, which the link path never reaches on a second tap.
- **A Google task deleted by hand was never restored.** The push skips on a
  payload hash, and the pull ignored a deleted task instead of marking its
  mapping, so the hash went on matching a task that was gone.
- **A granted household was missing from the global agenda**, so it was
  reachable by URL and not from the interface.

- **A household with no members could not be seen or reclaimed.** Instance
  administration has a household registry: it lists every household, says which
  have nobody left, and can grant a member or delete one.
  `TestAdminReclaimsAnOrphanedHousehold`,
  `TestAdminDeletesAnOrphanedHousehold`.
  Reading a household's contents is separate: an expiring, audited grant, which
  does not cover membership changes, deletion, export or connecting an
  integration. `TestAdminNeedsAGrantToReadHouseholdData`,
  `TestGrantDoesNotCoverWhatOutlivesIt`, `TestAGrantExpires`,
  `TestHouseholdAdminRoutesRefuseAnAPIToken`.
- **A household admin could invite an owner and outrank everybody.** The invite
  role is rank-checked like the role and removal routes.
  `TestInviteCannotOutrankTheInviter`.
- **A password reset was not bound to the address it was sent to.** The token
  stores the destination and consumption compares it; an unbound token is
  refused. `TestResetLinkIsBoundToTheAddressItWasSentTo`,
  `TestResetLinkWithNoRecordedAddressIsRefused`.
- **Google Tasks deletions were sent to the Calendar API.** Deletion dispatches
  on the mapping's surface. `TestTaskMappingsAreDistinguishableFromCalendarOnes`.
  This also closed the duplicate task a retired occurrence produced, because the
  tombstoned mapping is now actually removed.
- **The Google Tasks push rewrote every task on every pass.** The payload is
  hashed and unchanged tasks are skipped.
  `TestTaskPayloadHashTracksWhatGoogleCanSee`.
- **A member added after a reminder went out was never told.** Eligibility is
  per recipient and takes assignment into account.
  `TestAMemberAddedLaterStillGetsTheReminder`,
  `TestAnAssignedChoreStopsWhenItsAssigneeIsTold`.
- **`oauth_states` admitted every operation in token-lookup mode.** Lookup mode
  admits the consuming delete and nothing else.
- **A backup taken while the app was writing could archive a row without its
  file.** The script refuses a live instance unless `--live` accepts it, and the
  comment describes what the ordering does rather than what it does not.
- **The token scope requirement was inferred from the URL path.** It is declared
  at the route now. `TestSensitiveRoutesNeedAnAdminScopedToken`,
  `TestOrdinaryRoutesStillTakeAWriteToken`.
- **A reprojected occurrence kept its old local reading.** The upsert refreshes
  `due_local`, `due_timezone` and `all_day` on conflict.
- **A query comment was generated onto the wrong query.** Moved to the query it
  describes.
- **`audit_log` had no writer.** Instance administration writes to it, and a
  household can read its own at `GET /households/{householdID}/audit`.
