---
description: Browse the two-pane Reports workspace at /reports to view compliance, library health, metadata completeness, and rule pass-rate data across your library, plus the blast-radius and rule-written MusicBrainz ID reports of what an automated writer changed.
---

<!-- code: web/templates/reports_page.templ, internal/api/handlers_report.go, internal/api/handlers_blast_radius.go, internal/api/handlers_nfo_mbid.go -->

# View reports

The **Reports** workspace is a two-pane screen at `/reports` that gives you a bird's-eye view of your library's health, compliance, and metadata state. The left rail lists every available report; the right pane renders the one you select.

## Open the Reports workspace

Click **Reports** in the sidebar. The workspace opens with the Compliance overview active by default. You can also navigate directly to `/reports/{report-name}` (for example, `/reports/health`).

## The reports rail

The narrow rail on the left lists all built-in reports. A filter box at the top of the rail lets you type to narrow the list by name. Click any entry to load it in the right pane - the active entry is highlighted and the URL updates to match.

## Live reports

Six reports have fully implemented right panes:

### Compliance overview

Shows field and rule coverage across your library as a paginated artist table. You can search, filter by status, library, or health-score range, sort by any column, and export the current view to CSV.

The pane has two tabs:

- **Results** - the standard compliance list with per-artist health scores and violation counts.
- **Matrix** - a scrollable rule-by-artist compliance matrix for an at-a-glance view of which rules pass or fail across the catalog.

Use the **Run** button to refresh the pane from the latest data without navigating away.

### Library health

Shows a compliance score summary, total and compliant artist counts, a breakdown of missing metadata types (NFO, thumb, fanart, MBID), and a ranked list of the top failing rules with per-rule pass rates.

### Metadata completeness

Shows field-coverage percentages across your entire library and a table of the ten artists with the lowest completeness scores, broken down by library.

### Rule pass rates

Lists every configured rule with its pass count, evaluation count, and pass percentage for the current library state. Pass rates are color-coded: green at 80% or above, amber between 50-79%, and red below 50%.

## Blast radius

The blast-radius report answers "which values that I set did an automated change replace or blank". Click **Blast radius** in the reports rail to open it. The same rows are also available as a CSV spreadsheet, though only through the API for now - see [Downloading the CSV](#downloading-the-csv) below.

For each artist and field, the report shows the most recent change, and keeps it only when that change replaced or blanked a value that had been set. Two kinds of damage are reported, because both destroy what you set:

- **Blanked** - a value you had was emptied.
- **Replaced** - a value you had was overwritten with a different one.

A field whose value has since been put back drops out of the report automatically.

You can narrow the report by damage kind, by attribution, by field, or to a single artist. Both damage kinds are shown by default. The pane does not yet offer on-screen filter controls, so for now you set a filter by adding it to the page address; the pane reads the filters from the URL and keeps them as you page through results. The CSV download accepts the same filters. The [API reference](../api/index.md) lists the exact filter names and values.

When a filter matches nothing, the pane says so and tells you how many changes the report still holds behind that filter. It does not report an all-clear, because a filter matching nothing says nothing about the rest of your library.

### Putting a value back

Every row in the workspace pane has a **Restore** button that writes your old value back over what the automated change left. You can also tick the checkbox on several rows and use **Restore Selected** to put them all back in one go. The checkbox in the header ticks every row on the page you are looking at; because the report is paged, it cannot reach rows on other pages.

Restore is always two steps, and the first one never writes:

1. **Preview.** Stillwater checks each selected row against the current state of your library and reports how many of them can be put back, and how many cannot. Nothing has been written at this point.
2. **Confirm.** Only then does the write happen, and only for the rows the preview listed as restorable.

**A preview is not a promise.** Stillwater re-reads each value immediately before writing it, because a scan, a rule pass, or an edit you made in another tab can land in the gap between the preview and your confirmation. If the value changed in that gap, the restore is refused rather than overwriting the newer value with an older one. A row is also refused when the change record is gone, when the field keeps no change history, or when the row is itself an earlier restore, which would only chain undo onto undo.

Two refusals are specific to the value being put back. The first is a value the field will not accept, such as a name whose previous value was nothing but spaces, dashes, or underscores; restoring it would leave the artist with no usable name. The second is a name another artist now holds, since restoring it would recreate the duplicate that rename removed.

The name check runs while you are still deciding, so a row that cannot land is marked refused in the preview rather than at the moment you confirm. It is checked again as the value is written, because another artist can take that name in the gap, and a check that cannot complete refuses the row instead of letting it through.

That means a confirmed restore can come back reporting fewer values put back than the preview offered, including none at all. Stillwater tells you which happened:

- All rows restored - a success message with the count.
- Some restored, some refused - a warning naming both numbers. The restore is incomplete.
- Nothing restored - an error message with the refusal count.

Refused rows stay in the table so you can see they still need attention; only rows that were genuinely put back disappear from it. Each refused row carries its own reason underneath the Restore button, saying what to do about that particular row - the summary message gives you the counts, the row tells you why. The preview fills these in too, so you can read the reason before you confirm anything.

Whether retrying helps depends on the reason. Some refusals never clear, because they describe the value or the field itself: a field that keeps no change history, an old value the field will not accept, or a row that is itself an undo. Those call for a different fix rather than another attempt. Others describe the current state of something else, and clear once you have dealt with it. Reload the report so it reflects the current state, then try again. For a name another artist holds, rename or merge that artist first. A refusal that says the write was attempted and failed is the one where a plain retry is the right response.

Restoring a value does not republish it or re-run the writer that changed it. It does mark the artist for re-evaluation, so the next rule pass looks at it again. Only one restore can run at a time across the whole application; if another is already in progress, Stillwater says so instead of queuing yours.

### What the report can prove about who made a change

Every row is labeled one of two ways:

- **Automated** - written by a scan, an import, a metadata provider, or a rule. The source was recorded, so this is certain.
- **Unknown** - anything Stillwater cannot positively identify as an automated writer, so nothing falls outside the two counts. Most of these are recorded as a manual change. Stillwater began recording scan-driven changes separately on 2026-07-19; before that, a scan that changed a value was recorded the same way your own edits are. These rows may be your edits or may be automated changes, and Stillwater cannot tell them apart.

Rows with unknown attribution are always listed and always counted separately. Narrowing the report to automated changes hides those rows from the list but does **not** remove them from the counts, so you can always see how many there are. A number that quietly excluded them would understate what was lost.

### What the report covers

Only fields that keep a change history can be reported. The response lists both the covered and the uncovered fields.

Several editable fields keep no change history on the scan path, including disambiguation, name, and sort name. **A field's absence from this report is not evidence it is undamaged** if it is on the uncovered list - it means Stillwater has no record either way.

### How far back it goes

Change history is not deleted on a schedule, so the report reaches back as far as your history goes.

It is not unlimited, though: change history is kept until an artist is deleted or merged into another. Either removes that artist's history along with it, including anything this report would have shown for it. If you are cleaning up duplicate artists, run this report first.

### Downloading the CSV

The CSV carries the same rows plus the source label on each one. Note rows at the end restate the source limit, both field lists, and the retention boundary, so a spreadsheet you open weeks later still says what it does not cover. The export is capped at 10,000 rows and tells you when it was truncated.

There is no download button on the pane yet, so this export is reachable only through the API. The [API reference](../api/index.md) has the endpoint and its parameters.

## Rule-Written MusicBrainz IDs

This report answers "which artists did the automatic NFO rule fix pick a MusicBrainz ID for". It exists so you can find artists that fix may have misidentified. Click **Rule-Written MusicBrainz IDs** in the reports rail to open it, right next to **Blast radius** - both are automated-write reports the rail groups together. The same rows are also available as a CSV spreadsheet or as raw JSON through the API; see [Downloading the CSV](#downloading-the-csv-1) below.

Each row is one ID assignment: the artist, the current MusicBrainz ID it carries, the note the fix recorded at the time, and when it happened. If the fix wrote an ID for the same artist twice, you get two rows, because each one was a separate guess worth seeing. Every row has a **Review** link straight to that artist's page, since deciding whether a guessed ID is right means looking the artist up. You can narrow the report to a single artist by adding `?artist_id=` to the page address, the same way the blast-radius pane's filters work; the API also lets you sort by date or artist name.

The pane's caveat band sits directly under the report title, always visible - never behind a toggle you have to open. Read it before trusting the count: this report is a floor, not a census, and the reasons why are below.

Read-only. This report does not contact MusicBrainz, does not check whether an ID is correct, and does not change or undo anything. Deciding what to do about a row is yours.

### It filled blanks; it did not overwrite your IDs

This fix only ever ran on artists that had no MusicBrainz ID, so it never replaced an ID you had set. Every row is a blank field filled in with an ID that may be wrong. That is why there is no previous-value column: there was never a previous value.

### What the report cannot see

**This report covers the automatic NFO rule fix only.** The automatic match steps of the Identify flow can also assign a MusicBrainz ID and record no change at all, so artists they affect can never appear here, however long the report runs. The bulk rule run now records its own assignments too, but under a different, more specific label, so this report still will not list them, even though a record of them does exist and can be found on the artist's own history. So for the Identify flow this is a permanent limit of what is recorded; for the bulk rule run it is a scoping choice this report makes, not a gap that cannot be closed.

Two consequences worth stating plainly:

- This list is **not** the complete set of machine-assigned MusicBrainz IDs.
- **An artist's absence from this list is not evidence that a person chose its ID.** Stillwater does not yet record operator confirmation of a MusicBrainz ID, so "not on the list" means only that this particular fix did not write it.

### The counts are a minimum

Treat every count as a floor. Change history is kept until an artist is deleted or merged into another; either removes that artist's history along with it, including rows this report would have shown. A known side effect of these misidentifications was duplicate artists, so some affected artists have probably already been merged away and cannot be counted at all. The real number is at least as large as the number shown, and may be larger.

### Reading the recorded note

The note is shown exactly as it was written at the time, and Stillwater never tries to interpret it. Two wordings exist:

- Older entries record only the ID and the artist name.
- Newer entries also record the matched name, where the match came from, the confidence score, and the runner-up.

When you act on a row, use the current MusicBrainz ID, not the note. The ID in the note is what the fix wrote then; the artist may carry a different one now, or none at all. An artist with no MusicBrainz ID recorded today is shown as "none recorded" rather than left blank, because a blank cell reads as nothing to see.

### Downloading the CSV

Click **Export CSV** at the top of the pane, or reach the same file directly through the API. The CSV carries the same rows. Note rows at the end restate every limit above, so a spreadsheet you open weeks later still says what it does not cover. The export is capped at 10,000 rows and tells you when it was truncated.

## Additional reports

Six further reports appear in the rail and are coming in a future release:

| Report | What it will cover |
|---|---|
| Underrated artists | Artists with strong library presence but a low health score |
| Image coverage | Thumb, fanart, logo, banner, and backdrop coverage |
| Connection sync | Where each artist is registered across connected platforms |
| ID/Metadata coverage | Per-provider linking and metadata status |
| State records | Artist lifecycle and refresh history |
| Weekly review queue | Artists scheduled for manual review |

## Duplicate and foreign-file reports

The sidebar's **Reports** group also lists **Duplicate Artists**, **Backdrop Duplicates**, and **Unmatched Images**. These are dedicated pages at their own URLs (`/reports/duplicates`, `/reports/backdrop-duplicates`, `/reports/foreign-files`), not entries in the two-pane workspace's rail. The Duplicate Artists and Unmatched Images pills show a live count when there's something to review. See [Merge duplicate artists](merge-duplicate-artists.md) for the duplicate-detection and merge workflow.

## Backdrop duplicates

<!-- code: web/templates/backdrop_duplicates.templ, internal/api/handlers_backdrop_repair.go, internal/rule/fanart_repair.go -->

The **Backdrop Duplicates** report finds cases where the *same* backdrop picture has been written into several of one artist's backdrop (fanart) slots. This commonly happens when a media server's own image fetcher saves the same artwork under many tags, so one artist ends up with the same image repeated across `fanart.jpg`, `fanart2.jpg`, `fanart3.jpg`, and so on. It is an admin-only page; click **Backdrop Duplicates** in the sidebar's Reports group to open it.

The report scans every artist's backdrops on disk and finds **exact duplicates**: byte-for-byte identical files, matched by a content hash. Because a removed copy is identical to the one kept, collapsing them loses nothing.

That scan reads every backdrop file in the library, so it runs in the background rather than each time you open the page. The report shows the result of the most recent scan, with the time it was taken, so the numbers are a recent snapshot rather than a live count. The alternative would be re-reading the whole library on every page load, which on a large or network-stored library takes minutes.

Opening the page is what starts a scan: if none has ever completed, the page starts one in the background and shows you the current result immediately without waiting for it. If no scan has completed yet -- on a first run -- the page says the report is still being prepared. Reopen it once the scan finishes. The page deliberately does not show zeros in that state, because "nothing has been measured yet" and "your library is clean" are different answers.

The page summarizes how many artists are affected and how many exact redundant slots exist, with a per-artist breakdown. If some artists could not be scanned, a **Partial Scan** notice reports how many were skipped, so a partial result is never mistaken for a clean library.

### Collapse exact duplicates

Click **Remediate Exact Duplicates** to collapse the exact (byte-identical) redundant slots across the whole library in one pass. For each affected artist, the lowest-numbered backdrop slot is kept and the identical copies are removed, with the remaining backdrops renumbered into a gap-free sequence.

Remediation is safe by design:

- A backdrop you set or locked yourself is never removed -- operator-curated artwork is protected from this tool.
- An artist always keeps one copy of each distinct backdrop; the tool only removes proven duplicates.
- Only one remediation runs at a time, and it will not run while a bulk image action is in progress, so the two can never touch the same files at once.

Only the copies stored locally are collapsed; backdrops already pushed to a connected platform are not removed by this action.

### Perceptual duplicates

Some redundant backdrops are visually near-identical but not byte-for-byte the same file -- the same picture saved twice at different quality or resolution, for example. The exact-duplicate scan cannot see these, because it matches by content hash, and a re-encoded copy hashes differently even though it looks the same on screen.

Remediation reports these separately from the exact count it just collapsed, rather than folding them together. A run that removed only the byte-identical minority and left the look-alike majority in place should never read as a clean sweep -- "removed" and "declined to remove" are different outcomes, and the report keeps them distinguishable. This also means a re-run that appears to do nothing can be told apart from one that genuinely had nothing left to do: the first still shows a perceptual count, the second shows none.

If remediation has never run, or no report has ever measured perceptual redundancy, the count is shown as unknown rather than as zero -- an unmeasured library is not the same claim as a clean one.

## Platform backdrop duplicates

<!-- code: web/templates/platform_backdrop_duplicates.templ, internal/api/handlers_platform_backdrop_prune.go, internal/publish/backdrop_prune.go, internal/publish/reconcile.go (fanartDeficit), internal/rule/image_duplicate_platform.go -->

On Emby, platform sync is additive: pushing fanart never deletes a surplus copy on the server, so a redundant slot that the local Backdrop Duplicates report already cleaned up on disk can still linger there. (Jellyfin is different: a fanart push replaces that artist's whole backdrop list with your local set, so surplus copies, including ones added directly in Jellyfin, are removed by the next push.) The **Platform Backdrop Duplicates** report finds those leftover copies directly on your connected platforms. It is an admin-only page at `/reports/platform-backdrop-duplicates`.

The report re-reads every artist's backdrops from each connected platform and finds **exact duplicates**: byte-for-byte identical files, matched by a content hash, the same standard the local report uses. It is a dry-run: nothing is deleted until you choose to prune.

That sweep asks every connected platform about every artist, so it runs in the background rather than each time you open the page. The report shows the result of the most recent sweep, with the time it was taken, so the numbers are a recent snapshot rather than a live count. The alternative would be querying every platform for every artist on every page load, which on a large library takes a minute or more before the page can draw anything at all.

Opening the page is what starts a sweep: if none has ever completed, or the last one is more than twelve hours old, the page starts one in the background and shows you the current result immediately without waiting for it. If no sweep has completed yet -- on a first run -- the page says the report is still being prepared. Reopen it once the sweep finishes. The page deliberately does not show zeros in that state, because "nothing has been measured yet" and "your platforms are clean" are different answers.

The page summarizes how many connections and artists are affected and how many redundant backdrops exist, with a per-artist, per-platform breakdown. If some artist/connection scans could not complete, a **Partial Scan** notice reports how many were skipped, so a partial result is never mistaken for a clean sweep.

### Prune platform duplicates

Each row on the report carries a **Prune This Artist** button, and the page as a whole carries **Prune All Artists**. Both delete the exact (byte-identical) redundant backdrops, keeping one surviving copy per artist per platform. The prune re-scans each platform immediately before deleting, rather than trusting the report you're looking at, so it never acts on a stale count. Only one prune runs at a time, whichever button started it; starting a second while one is in progress is rejected rather than allowed to overlap.

The per-artist button exists so the first real use of an irreversible sweep does not have to be a library-wide one. Deleting a backdrop from a media server is not something Stillwater can undo. Being able to try it on one artist, look at the result in Emby or Jellyfin, and only then run it everywhere is the difference between trusting the feature and guessing about it.

There is deliberately no way to run the prune without saying which of the two you mean. A request that names neither one artist nor the whole library is refused rather than quietly treated as "everything".

You can also rehearse a run before committing to it. Through the [API](../api/index.md), a dry run that succeeds returns the complete plan -- for every copy it would delete, which copy would survive it -- and deletes nothing at all. A dry run that fails partway through your library returns the plan it had built up to that point rather than the whole one, so treat a failed rehearsal's plan as a partial picture. Every entry in that plan says what became of it: deleted, skipped, failed, or (in a dry run) merely planned. Read those rather than working it out from the total, because they are written as the work happens and cannot disagree with it.

By default, the prune only ever removes copies that are byte-identical to a kept survivor, so no distinct artwork is ever lost. If a platform's copy is later needed again, re-running fanart sync from the local library re-pushes it from the local survivor.

### Prune near-duplicate copies

Most redundant platform backdrops are not byte-identical. When Emby or Jellyfin re-saves an image Stillwater pushed, or the same picture was pushed at two resolutions, the copies look the same but differ in their bytes, so the default prune cannot see them. Through the [API](../api/index.md), setting `perceptual` on a prune request adds a second pass that also removes copies that are the same picture, judged by perceptual hash at the "No duplicate images" rule's default similarity (90%). The rule's similarity is configurable; the prune's is fixed at that default. It is off unless you ask for it, because it is a similarity judgment rather than an exact match. The report page's buttons and counts still cover exact copies only.

Unlike exact copies, near-duplicates are not interchangeable, so the prune chooses which one to keep. In order, it keeps:

1. the copy that is byte-identical to one of the artist's local fanart files, since your local folder is the source of truth;
2. otherwise the larger image (more pixels);
3. otherwise the larger file, which at the same size usually means less compression;
4. otherwise the copy in the lower slot.

A platform copy that matches one of your local fanart files is never removed by this pass. A locked artist gets the exact pass only, and so does an artist with any locked or hand-set fanart slot: Stillwater cannot tell which copy on the server is the one you chose, so it leaves the judgment alone for that artist.

Similarity is not transitive. If image A resembles B, and B resembles C, A and C can still be different pictures. The prune only removes a copy that directly matches the copy being kept, so which end of such a chain survives depends on which copy is kept: if B is kept, A and C both match it and both go; if A is kept, B goes and C, which does not match A, stays. A copy that matches nothing being kept is never removed.

If any of an artist's backdrops on a server cannot be read as an image, the near-duplicate pass is skipped for that artist on that server. If the artist has no local image folder, any of its local fanart files cannot be read, or its folder holds no fanart at all (which is what a disconnected drive looks like), it is skipped for that artist on every server. Each skip is reported as a failure, and the exact pass still runs. Nothing is deleted on a judgment made with an image it could not see.

Two limits to know before you opt in. The perceptual hash looks only at brightness, not color, so a color image and a grayscale or sepia version of it count as the same picture: the prune keeps the larger one and removes the other from the server, unless the smaller one matches one of your local fanart files, in which case the smaller one is kept. And a near-duplicate prune only stays in effect if your local folder does not itself hold near-duplicates of the same picture; otherwise the background sync sees a local image missing from the server and pushes it back. Clean the local folder first with the "No duplicate images" rule in the [rules catalog](../reference/rules-catalogue.md).

The "No duplicate images" rule can also do this cleanup for you, one artist at a time. Its `prune_platform_copies` option is off by default and only an administrator can turn it on. You set it on the Settings page: open the Rules tab, find "No duplicate images", select **Configure**, and use the switch labeled "Also delete near-duplicate backdrops on media servers". Turning it on asks you to confirm when you save. Through the [API](../api/index.md) you can do the same with `PUT /api/v1/rules/image_duplicate`, sending `"prune_platform_copies": true` inside `config` (or `false`, or omit it, to turn it off; the change applies to the next fix). Send the rule's whole `config`, because the request replaces it. When it is on, each fix for that rule cleans the artist's local folder first, then runs this near-duplicate prune for the same artist at the rule's similarity threshold. That order matters, because it is what stops background sync pushing a removed copy back. The option applies to every way the fix runs, including Fix All and auto mode, so turning it on means you accept unattended deletions on your media servers. Each fix result lists, for each server, how many backdrops it removed and which slot it kept, and every removal is written to the log. A fix that removed anything from a server offers no undo. If the rule's similarity threshold is set below 85%, the server cleanup refuses to run and the fix result says so; the local cleanup still runs. While the option is on, the rule also raises a finding for an artist whose server holds near-duplicate backdrops even when the local folder is clean; the finding names the server and how many backdrops are redundant, and fixing it runs this cleanup. Those findings come from a background check that runs every 15 minutes, so they can take a while to appear after you turn the option on. See the [rules catalog](../reference/rules-catalogue.md).

Rehearse it first. A dry run with `perceptual` set lists every planned deletion with the slot that would be kept and a `tier` of `exact` or `perceptual`, so you can see which deletions rest on a similarity judgment before anything is removed. The slots in the plan are the ones the dry run saw. The kept copy can sit in a higher slot than the copies being removed, and the media server renumbers slots after every delete, so the prune tracks where the kept copy moves to as it works.

A prune stays in effect across Stillwater's background reconciliation pass. That pass only re-pushes an artist's fanart when the platform is missing one of the artist's *distinct* local images, so a platform reduced to one copy of each image is left alone even when the artist's local folder still holds identical copies of its own. A platform that is genuinely missing one of your local images is still repaired, including after an interrupted Jellyfin push. The one exception is an interrupted push that had already sent every distinct image and was missing only an identical copy: that looks exactly like a prune, so the background pass leaves it alone, and your next fanart push restores the copy. A fanart push you trigger yourself, such as a reorder or delete on the Backdrops tab, still sends the whole local set, identical copies included. To stop a pruned copy coming back that way, remove the local copy too (the "No byte-identical images" rule in the [rules catalog](../reference/rules-catalogue.md) does this).

If a prune fails partway through -- a platform connection drops midway, for example -- you are told how much it actually removed before it stopped, not just that it failed. The prune works through your library page by page, deleting as it goes, so a failure on a later page does not undo the deletions a completed earlier page already made. Being told "failed after removing 40 backdrops" instead of a plain "failed" is what lets you tell a run that changed nothing from one that partly succeeded, and decide whether trying again is even necessary.

After a prune, the report goes back to saying it is still being prepared, and a fresh sweep starts in the background. It does not keep showing the rows it listed a moment ago. Every one of those rows is a claim about a copy the prune just deleted, so leaving them on screen would re-arm the prune button against images that are already gone. The per-platform duplicate counts under **Images** in the sidebar refresh for the same reason, so the two surfaces cannot end up disagreeing about artwork that is no longer there.

That fresh sweep follows the same background-sweep rules as any other. So if a sweep ran shortly before you pruned, the page can sit in the "still being prepared" state for up to fifteen minutes before the next one may start. This is expected rather than a fault: the report is telling you it has not re-measured your platforms yet, instead of showing a number it can no longer stand behind. Reopen the page once the sweep completes.

## Cross-artist backdrop pollution

<!-- code: internal/api/handlers_phash_repair.go, internal/rule/phash_repair.go, internal/publish/phash_platform.go (skipped-connection failures) -->

Where the two duplicate reports above find the *same* backdrop repeated within *one* artist, this report finds the harder case: a backdrop that belongs to one artist has bled into a **different** artist's backdrop slots. This happens when a media server's image fetcher saves an artist's promo shot under the wrong artist, so the picture ends up mirrored across two artists' fanart. The report matches backdrops by visual near-similarity (a perceptual hash) rather than byte-for-byte, because a re-encoded or resized copy is no longer byte-identical but is still the same picture in the wrong place.

Because the signal is a visual match, it is inherently ambiguous: two artists can legitimately share a picture (a duo, a collaboration, a festival photo), which looks identical to pollution. Every action below is built to absorb that ambiguity rather than assume it away, which is why the back-out is designed to be undone.

### Back out polluted backdrops

Remediation quarantines each flagged backdrop, removes it from the artist locally, and deletes the mirrored copy from your connected platforms. It is admin-only.

This report has no screen of its own: unlike the two duplicate reports above, there is no page to open and no button to click. You run the back-out through the API, which is where the [API reference](../api/index.md) documents the request in full. What it asks of you is worth knowing before you run it:

| Option | Meaning |
|---|---|
| Artist | Scope the back-out to a single artist. |
| All artists | Run library-wide. You must choose one scope or the other - a request with neither is rejected, so a forgotten scope can never become a library-wide delete. |
| Dry run | Preview the outcome without changing anything. |
| Tolerance | Optionally override the similarity cutoff, as a number above 0 and no greater than 1. Anything else is rejected rather than quietly falling back to the default. |

Remediation is designed to be safe on an ambiguous signal:

- It re-detects fresh from the current library at the moment it runs, never acting on a report that may have gone stale since you viewed it.
- Before removing any backdrop it re-checks the picture against the bytes on disk - both the suspect and the artist it collided with - and skips anything that no longer confirms the match.
- It copies the picture into a durable quarantine **before** removing the original, so a removed backdrop can be restored.
- The platform-side delete happens only after the local removal has committed. A picture on a media server is deleted only if it looks like a removed picture **and** its exact content is the content that was just moved to quarantine and can still be read back from there. Looking alike is never enough on its own.

What that means for your media servers: a copy on the server that is exactly a picture the back-out removed is deleted, as long as the quarantined file can be read back and verified. That includes a picture Stillwater imported from that server, even though the imported file carries a note about where it came from and so is not byte-for-byte the server's copy: the two are matched by their picture content and only when they have the same known rotation setting. For a JPEG, all embedded EXIF and XMP metadata is ignored on both sides (the note, and anything the server's own copy carries). For a PNG, only the text description chunk is ignored, which is where the note lives. The deleted picture's content is in quarantine, so a restore can put it back on disk. A restore uploads the quarantined file, which carries Stillwater's note rather than the server copy's own metadata, and does not upload it to a server that still holds a similar picture. If the artist keeps another identical copy locally, the server copy is still removed.

A look-alike with different content stays where it is. A WebP original is converted to PNG when it is imported, so its server copy never matches and stays. The same goes for a different picture you keep, a copy whose rotation setting differs, and a copy your media server re-saved so that its picture data no longer matches your file. A copy is also left and listed when the quarantined file is missing or damaged. It is not a failure and nothing is deleted. The result lists each one as `platform_left`, with the connection and the content hash, so you can see what is still on the server. There is no option to delete such a copy through this back-out, because Stillwater could not confirm that its content is safely in quarantine, so a restore might not bring it back. Remove it in the media server itself if you want it gone.

Stillwater also re-reads each picture on the server just before deleting it. If the server's pictures change while the delete is running (for example you delete one in the media server at the same moment), it looks again once, and if the list keeps changing it stops and reports a failure. A very short window remains between that check and the delete itself, because the media server offers no way to delete only if unchanged.

The response summarizes how many artists were processed, how many slots were removed, quarantined, or skipped, and any failures, with a per-slot breakdown. On a dry run, slots are reported as "would-remove" and nothing is touched. Each run is tagged with an operation id - keep it if you may want to restore the run later. If you no longer have it, the API can list an artist's back-outs, newest first, with each run's operation id. The list shows only back-outs that still hold quarantined backdrops, so a back-out you have fully restored no longer appears.

To commit exactly what you previewed, bind the run to the preview. Every outcome in the response carries a `content_sha256`, the hash of the file's current content (it is left out when the file could not be read). Do a dry run for one artist, check the outcomes, then send the real run with `expect`, a list of the `content_sha256` values you approved. Only images whose current content is in that list are removed. Any other flagged image is skipped with the reason `not_previewed`, so a backdrop that was swapped, or newly flagged, since the preview stays put. If a file changes after that check but before it is moved to quarantine or removed, it is skipped as `content_changed` and stays on disk with its new content. If the file cannot be read again at that point, it is put back untouched and skipped as `read_failed`, because nothing is known about its content. `expect` works for a single artist only, so combining it with all artists is rejected. An empty list and an explicit null are rejected too, rather than read as "no constraint". Omit `expect` for no constraint.

The result also reports what happened on your media servers. `platform_deleted` counts the mirrored backdrops confirmed deleted from them: after deleting, Stillwater re-reads the server, and only a picture that is really gone counts, so a server that accepts a delete and ignores it counts zero and is reported as a failure. `platform_failures` lists one item per backdrop and connection where the delete did not complete (a run that backs out two backdrops against one failing server reports two items), each naming the artist and file, with one of a few fixed messages rather than the server's own error text. That includes a connection that was skipped because it is disabled, unhealthy, or has image writes turned off, so the polluted picture may still be on that server. These are two different cases. In the first, the delete on the media server failed, so the server may still hold the picture. In the second, the picture was deleted from the server but the information needed to restore it there could not be saved, so a later restore will not put it back on that server. A platform failure never undoes the local removal: the backdrop is still quarantined and removed locally. `platform_left` is not a failure: it lists look-alike pictures that were deliberately left on a server (one item per artist, connection, and content hash), so a run can report zero failures and still leave a similar picture on a server. Because the local copy is already gone after a back-out, a second run has nothing left to act on, so `platform_left` is a report to act on in the media server, not a list to feed back into another run.

When a run is started from the Action Queue, a platform failure shows up in the result message too: it says the local copy was removed but media servers may still hold the picture. It also says when similar pictures were left on a server because their content could not be verified against the quarantined files.

### Restore a back-out

If a back-out removed a backdrop that was not actually pollution, the restore puts that operation's quarantined backdrops back - both locally and on the platforms they were deleted from. It is admin-only.

The restore runs through the API too, and needs two things: the artist, and the operation id from the back-out run you want undone. A request missing either one is rejected, so a restore can never guess which run you meant. The [API reference](../api/index.md) has the request itself.

Restore is content-addressed: it appends a recovered backdrop at the next free slot rather than trying to put it back at its old position, because removal renumbers the survivors and the old position no longer exists. Appending can never overwrite another backdrop. Each quarantined picture lands in one of three states, reported separately so a restore that needs your attention is never mistaken for a clean one:

- **Restored** - the backdrop was written back to disk.
- **Already present** - a byte-identical copy was already on disk, so the local restore had nothing to do. The quarantined copy is removed only once the server restore also succeeded.
- **Needs review** - a surviving backdrop only *resembles* the quarantined one but is not identical, so the restore was declined and the quarantined copy is kept for you to settle by hand. This is deliberately not counted as success.

The restore response also reports the media-server side, separately from the on-disk counts. `platform_restored` counts backdrops uploaded back to a server, `platform_already_present` counts servers that already held a similar picture (matched by visual similarity, so not necessarily identical), and `platform_failures` lists one item per backdrop and connection where the upload did not complete, each naming the artist and file (including one skipped because it is disabled, unhealthy, or has image writes off). When a server upload fails, the quarantined copy is kept even though the local restore succeeded, so running the same restore again retries the upload.

### One repair at a time

Both actions, the two duplicate remediations above, and any bulk image action all share a single lock: only one runs at a time, and starting one while another is in progress is rejected with a "backdrop repair or bulk action is already in progress" response rather than allowed to overlap. They all rewrite an artist's backdrop files on disk, so this keeps two runs from ever touching the same files at once.

## Background appearance

The card surfaces in the Reports workspace follow the **Background Opacity** preference. See [Customize preferences](customize-preferences.md#background-opacity) to adjust the frosted-glass opacity of cards and panels.
