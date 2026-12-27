# AIBrix website

The [website](../website/) uses Next.js and Fumadocs to export static HTML.

## Documentation changes

Edit the matching MDX files in [English](../website/content/docs/en/) and
[Simplified Chinese](../website/content/docs/zh/) together. Keep the same path
and heading IDs in both languages. Use each folder's `meta.json` to set the
sidebar title and page order. The homepage uses titles and descriptions from
the documentation front matter.

Keep shared illustrations in `website/public/images/docs/` and downloads in
`website/public/files/`. Reference public assets from the site root.
Use `<include lang="yaml">relative/path/to/sample.yaml</include>` to display
a repository example directly. Resolve the path relative to the MDX file.
Use `meta="lines=1-31"` to include a range of lines, or
`meta="start-at=imagePreload: end-before=custom: dedent=2"` to extract a
section between two markers and remove two leading spaces. The build fails
if the range or markers do not match the file.

Add `lineNumbers {2,4-6}` after the language on a code fence or in an
include's `meta` attribute to number lines and highlight specific ones.
In shell transcripts, prefix commands with `$ ` so the copy button skips
the output. Use `$$` on separate lines around display equations.

## Blog

Add an article to [website/content/blog](../website/content/blog/) as
`YYYY-MM-DD-slug.mdx`. Set `title`, an ISO 8601 `date` with a time zone, and
an `authors` list in the front matter. Both languages display the same article.
Store the cover as `website/public/images/blog/slug/cover.svg`, illustrations
alongside it, and videos in `website/public/videos/blog/slug/`.

The original articles and media were imported from
[aibrix/aibrix.github.io](https://github.com/aibrix/aibrix.github.io/tree/899799a4c2ab05d9d3fb371d7244e79ab3454d27)
under the [Apache 2.0 license](../website/content/blog/LICENSE). Maintain posts
in this repository.

## Local preview and verification

Use Node.js 24, npm, a full Git checkout and an authenticated GitHub CLI.
CI uses a read-only `GH_TOKEN`. Each build resolves the latest commit on
`vllm-project/aibrix`'s `main` branch and fetches missing Git history.
The first page of authors is always refreshed. Older commit associations
are cached in `website/.generated/` for up to 24 hours.

Keep [the contributor registry](../website/data/contributors.json) in its
original order. Each row reserves a card number and records the GitHub user
ID and first commit used to draw the card. Commit newly appended rows with
your changes so clean builds retain those assignments. CI does not push them.

The browser loads the GitHub star count from Shields.io once per page session.

Run from the repository root.

```sh
cd website
npm ci
npm run dev
```

Open [the local preview](http://localhost:3000/). Stop the development server
before running the production build and export checks from `website/`.

```sh
npm run build
npm test
```

The build writes the site to `website/out/`. Serve this directory at the
domain root. The checks verify bilingual coverage, search entries, blog
routes, links, anchors and static assets.
