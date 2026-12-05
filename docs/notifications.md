# Account notifications

The user inbox belongs to User Intelligence (`github.com/open-rails/user-intelligence`): its storage, HTTP routes, browser client and UI components. It is independent of the host's authentication. ContentKit receives its producer's `notify.Publisher` (`github.com/open-rails/helpers/notify`) as `contentkit.Deps.Notifications`, such as `in.Publisher(scope, "contentkit")` from a host's `inbox.New` that declares `inbox.Producer{Name: "contentkit", Origin: notify.OriginScope{System: "contentkit", Scope: appID}, Visibility: notify.VisibilityApp}` (User Intelligence's `notify`). A nil publisher disables user notifications. ContentKit creates no fallback inbox, mounts no notification routes and exposes no notification client or UI.

The publisher has two operations: `Publish` creates or updates exact producer identities; `Withdraw` removes obsolete identities from the active inbox. Both accept bounded batches and an optional existing PostgreSQL transaction. ContentKit supplies its source transaction, so the comment/reaction change and the inbox update commit together or roll back together: the inbox lives in ContentKit's database (`inbox.Inbox.Publisher`). An inbox in another process cannot join that transaction; it would need ContentKit's own delivery job, which it does not have. The host's inbox binds the producer's origin and app visibility.

A notice is current state under a deterministic ID. Each publication and withdrawal carries ContentKit's sequence for that notice: `content_comment_notifications.sequence`, stamped `greatest(sequence + 1, the database clock in microseconds)` under the notice's row lock, so it rises in commit order and past what a restored database numbered before. The inbox applies a change only past the notice's stored sequence. A publication with new content over a shown notice updates it in place and marks it unread again (`inbox.Config.QuietUpdates` keeps it read); the same content again changes nothing. A withdrawal is kept as a tombstone with its sequence, so a delayed older change never revives it, and a newer publication shows the notice again, unread. The inbox drops an erased recipient's notices without failing the batch.

## Comment events

A visible reply publishes `comment.reply:<reply UUID>` to the parent author. A like publishes one `comment.liked:<comment UUID>:<liker id>` notice per liker and comment: unliking withdraws it and liking again reopens the same notice. Self replies/likes and anonymous recipients do not produce notices. Payloads carry content/comment references and the actor ID, not copied comment bodies. Hosts resolve those references through their normal content access rules. Hiding an account withdraws its comment-like notices and suppresses notices for likes made while hidden. Unhiding publishes its current likes with the same identities only for approved, undeleted comments whose authors are not hidden.

Deleting or hiding a parent preserves its replies, but withdraws their notices to that parent. Deleting or hiding a reply withdraws that reply's exact emitted notice. Restoration publishes the same deterministic ID again, at a newer sequence; the inbox shows it again, unread. ContentKit keeps each notice's first creation time, so publishing a shown notice again is the same state. No wildcard ID ranges or inbox scans occur. `content_comment_notifications` is ContentKit's source transition ledger: which notices it published or withdrew. It contains no inbox payload or user read/archive state.

## Host publication and UI

An application declares its own producer in the same inbox and publishes through it:

```go
publisher, err := in.Publisher(scope, "application")
if err != nil { return err }
err = publisher.Publish(ctx, []notify.Publication{{
    RecipientID: accountID,
    ID: "task:" + taskID,
    Sequence: changedAt.UnixMicro(),
    Kind: "application.task-ready",
    Data: payload,
    CreatedAt: createdAt,
}})
```

Later, the authoritative producer calls `Withdraw` with the same recipient and ID and a newer sequence. Local read/unread and archive/restore actions remain independent of that business resolution.

The browser uses `@openrails/user-intelligence-ui` (`createInboxClient`, `NotificationInbox`, `NotificationBell`). OpenRails' BillingUI owns billing notice wording and actions; ContentKit has no intermediate notification transport or duplicate components. General retained platform event logs and `preference_sync` are independent.

## Account cleanup

The host erases an account's inbox in its own account erasure (`Store.EraseRecipientTx`); ContentKit neither reads nor erases it.

Erasing an account withdraws the notices for its likes and deletes their identities, which name the liker. The live notices of its replies are published again under the same identities, without its actor ID.

Account lifecycle cleanup keeps its erasure intents, receipts and content-only restore checks in the account schema.
