gphotos-cdp
========

gphotos-cdp is a program that downloads your photos stored in Google Photos.

Usage
--------
```
# Opens browser for authentication, downloads all photos to ./photos
gphotos-cdp -dldir photos

# To run headless, you must first run:
gphotos-cdp -dev -dldir photos

# After successful authentication, you can stop the process and run this instead:
gphotos-cdp -dev -headless -dldir photos

# To sync a single album, you can use the -album flag:
gphotos-cdp -dev -dldir photos -album 1234567890ABCDEF

# For more options, check the help output:
gphotos-cdp -h
```

Engines
--------

`-engine auto|api|dom` (default `auto`). The `api` engine lists the library, diffs it
with the download directory and downloads the missing originals through Chrome's
download manager, `-workers` (default 4, max 8) at a time. `auto` uses it and falls
back to the per-item `dom` engine for the whole run if the api cannot be used.

- Files and `<id>/` folders are the same as the dom engine's. The mtime is the capture
  instant, seconds kept (the dom engine reads the date shown in the UI with its GMT label:
  the same instant, seconds zeroed). Metadata goes to
  `<dldir>/.meta/<id>.json` (`-sidecars=false` to disable).
- Failed items are skipped and listed in `<dldir>/.failed` (same format and rules as
  the dom engine); the run stops after `-maxfailures` consecutive failures.
  `-n`, `-from`, `-to` (both inclusive) and `-album` work. `-from` and `-to` are
  wall-clock dates of the photo (as shown in the app); the listing is asked for a window
  widened by 14 h on each side to cover every time zone, and filtered exactly afterwards. `-album` lists the whole
  library first: album item keys are album-scoped and are joined to library ids by
  their dedup key. Items of a shared album that are not in your library (other
  people's photos and videos) are saved under their album-scoped key. Photos are
  resolved like the page does when a shared album is opened through its share link
  (the album's share key comes from the album list; an album the account joined has none, and the page then sends none); a motion photo comes as a zip of
  a still and a video, which is extracted into the item's folder. If an album-only
  photo cannot be resolved (the server refuses the lookup) it fails like any
  other item and is also counted as `album_unfetchable` in the summary.
  A live (motion) photo, in the library or in an album, comes as a zip of a still and
  a video: both are extracted into the item's folder (the zip is not kept). A Samsung
  motion photo comes from the same kind of URL as the photo alone (the video is inside
  the jpeg): it is saved as is, checked by its exact name. A HEIC photo
  is served by Google as a jpeg of the same name: it is saved under the announced `.jpg`
  name, as the page's own download does. An edited live photo is not supported and fails
  the item (not counted in the failure streak).
  Archived items are skipped like the stock tool does unless `-archived` is given.
- `-list` and `-albums` print JSON lines (items / albums) and download nothing. Items
  carry `dedup_key`; `-list -album KEY -resolve` also lists the library (slow) and adds
  `library_id` to the album items found in it.
- `-removed` writes `<dldir>/.removed` (ids no longer in the library) after a complete
  library listing. Nothing is ever deleted.

Failures and limits
--------

- An item that fails to download (page does not load, download does not start, ...)
  is skipped with a warning and the sync goes on. It has no files in `<dldir>`,
  so the next run tries it again. Skipped items are listed in `<dldir>/.failed`
  (item id, time, error; rewritten at the end of each run with the items that still
  fail). Items that were already listed there are retried but do not count towards
  the limit below.
- `-maxfailures N` (default 5): stop with an error after N consecutive failed items.
  Items whose page did not load have a limit of 4*N. A lost browser, a signed-out
  session or a full disk always stop the run. For the api engine, items that were
  already in `.failed` count towards their own streak, which stops the run at 4*N, so
  a night where Google refuses everything still ends; known-permanent errors (a zip
  download, an album photo outside the library) count in neither. An HTTP 429 (or
  401/403) from the web endpoint, or a captcha, "unusual traffic" or sign-in page,
  stops the run at once: no retry and no backoff. The api engine also stops when
  nothing moved for 20 minutes.
- The DOM engine ends with "blocked by Google" (not "login failed") on a captcha, sorry or
  "unusual traffic" page, so a wrapper can tell the two apart.
- On a fatal error the api engine writes only `error.png`; the dom engine also writes
  `error.html` with all scripts and hidden inputs stripped. Both files are mode 0600.
- With `-headless` and no `GPHOTOS_EMAIL`, any accounts.google.com page during login
  fails at once with "login failed". Each chooser, email or password step runs at
  most once, and the whole login is bounded by 2 minutes.
- `-n N`: stop cleanly (exit code 0) after N new items were downloaded. An edited item
  that also has an `_original` file counts once.

Languages
--------

The Google Photos UI is read through its labels, so the labels of the account's
language are needed. `locales.yaml` is built into the program (en, es, es-419, nl, fr).
The page's language is matched exactly first, then by its base language
(`fr-FR` uses `fr`). To fix or add a language, point `GPHOTOS_LOCALE_FILE` to a YAML
file in the same format: each entry in it replaces the built-in entry of that name
entirely (it is not merged), so copy the built-in entry and edit it.

What?
--------

This program uses the Chrome DevTools Protocol to drive a Chrome session that
downloads your photos stored in Google Photos.
For each downloaded photo, an external program can be run on it (with the -run
flag) right after it is downloaded to e.g. upload it somewhere else. See the
upload/perkeep program, which uploads to a Perkeep server, for an example.


Why?
--------

We want to incrementally download our own photos out of Google Photos. Google offers
no APIs to do this, so we have to scrape the website.

We can get our original photos out with [Google Takeout](https://takeout.google.com/),
but only manually, and slowly. We don't want to have to remember to do
it (or remember to renew the time-limited scheduled takeouts) and we'd
like our photos mirrored in seconds or minutes, not weeks.


What if Google Photos breaks this tool on purpose or accident?
--------

I guess we'll have to continually update it.

But that's no different than using people's APIs, because companies all seem to
be deprecating and changing their APIs regularly too.

