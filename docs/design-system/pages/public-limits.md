# Public limits

The standalone dashboard at `limits.ufobe.com/` reads the [version 1 snapshot](../../designs/fleet-people-access.md#public-limits-snapshot). Use the [dashboard scene](../../../packages/ui/book/scenes/pages/public-limits/dashboard) for the shared composition.

Subscriptions use aligned window, use, history and reset columns on wide screens. They stack on narrow screens. The history selector changes every chart and defaults to 7 days. Charts share a 100% scale and keep gaps distinct from measured zeros. A reading at or above 90% uses the attention color alongside its numeric value. Monthly usage expands in place to show both months and latest reading times. All dates and times use UTC.

Availability, missing readings, and snapshot freshness are separate. The page shows distinct loading, empty and unavailable states. It refreshes once per minute while open. A failed refresh, an offline launch from a cached snapshot, or a snapshot at least two publication intervals old shows the original timestamp as out of date.
