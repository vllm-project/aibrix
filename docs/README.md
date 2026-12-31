# AIBrix Website

The site uses Next.js and Fumadocs to build MDX guides and blog posts into
static HTML hosted on [Read the Docs](https://aibrix.readthedocs.io/).

## Directory Structure

```text
website/
├── app/                  # Pages and routes
├── components/           # UI components
├── content/
│   ├── docs/             # Documentation
│   │   ├── en/           # English
│   │   └── zh/           # Chinese
│   └── blog/             # Blog posts
│       ├── en/           # English
│       └── zh/           # Chinese
├── lib/                  # Utilities and content processing
├── public/
│   ├── docs/             # Guide images and videos
│   ├── blog/             # Blog covers, images, and videos
│   ├── images/           # Shared site images and logos
│   └── files/            # Downloads
├── styles/               # Stylesheets
└── tests/                # Website tests
```

Paths below are relative to `website/` unless noted otherwise.

## Contributing Documentation

- Add or update matching MDX files in `content/docs/en/` and `content/docs/zh/`.
  Keep the same relative paths and heading IDs in both languages.
- Update the `pages` array in both folders' `meta.json` files when adding,
  removing, or reordering pages. Use filenames without the `.mdx` extension.
- Set `title` in the front matter and add a short `description` when available.
- Share images and videos between languages in `public/docs/<topic>/`.
  Use the guide filename without `.mdx` as the topic. Link to media using
  `/docs/<topic>/<filename>`.
- Use `<include>` to display existing YAML manifests. Resolve paths relative
  to the MDX file.
- Use fenced code blocks for syntax highlighting, line numbers, highlighted
  lines, and Mermaid diagrams. Use `$$` on separate lines for display math.

The build generates the search indexes and sitemap automatically.

See Model Warmup in [English](../website/content/docs/en/features/model-serving/model-warmup.mdx)
and [Chinese](../website/content/docs/zh/features/model-serving/model-warmup.mdx),
along with the [sidebar configuration](../website/content/docs/en/features/model-serving/meta.json).

## Contributing Blog Posts

Create `YYYY-MM-DD-slug.mdx` in `content/blog/en/` for English posts.
The blog lists posts newest first by `date`.

### Front matter

| Field | Required | Value |
| --- | --- | --- |
| `title` | Yes | Article title |
| `date` | Yes | Quoted ISO 8601 timestamp with a time zone |
| `authors` | Yes | List of author names |
| `description` | No | Short summary |

### Media

Store the cover, images, and videos in `public/blog/YYYY-MM-DD-slug/`.
Use the post filename including the date, omit `.mdx`, and name the 16:9
cover `cover.svg`. Link to media using `/blog/YYYY-MM-DD-slug/<filename>`.

```text
content/blog/en/2026-10-12-modelclaim-gpu-sharing.mdx
public/blog/2026-10-12-modelclaim-gpu-sharing/
├── cover.svg
├── architecture.png
└── demo.mp4
```

See the [ModelClaim post](../website/content/blog/en/2026-10-12-modelclaim-gpu-sharing.mdx) and [its media](../website/public/blog/2026-10-12-modelclaim-gpu-sharing/).

The original posts and media came from [aibrix/aibrix.github.io](https://github.com/aibrix/aibrix.github.io/tree/899799a4c2ab05d9d3fb371d7244e79ab3454d27) under the [Apache 2.0 license](../website/content/blog/LICENSE).

## Local Development

Use Node.js 24 and npm.

### Preview

Start the development server from the repository root.

```sh
cd website
npm ci
npm run dev
```

Open [localhost:3000](http://localhost:3000/).

### Build and test

Stop the development server, then run these commands from `website/`.

```sh
npm run build
npm test
```

The build writes static files to `website/out/`. Tests check bilingual
coverage, search indexes, metadata, internal links, anchors, and assets.

## Deployment

Open the Read the Docs preview from the pull request checks to review your
changes. Read the Docs rebuilds the live site when changes merge into `main`.
