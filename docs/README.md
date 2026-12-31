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

- When you add or edit a guide, update both `content/docs/en/` and
  `content/docs/zh/`. Use the same subfolders, filenames, and heading IDs
  in both languages.
- To add, remove, or reorder pages in the sidebar, edit the `pages` list
  in each language's `meta.json` file. List the filenames in the order
  you want them to appear, without the `.mdx` extension.
- To show a YAML manifest from the repository, use `<include>` with a path
  relative to the MDX file.
- To highlight syntax, write the language name after the opening backticks.
  You can also show line numbers and highlight individual lines.
- Use a Mermaid code block for diagrams.
- For display math, put `$$` on its own line before and after the equation.

### Front matter

```yaml
---
title: "Your document title"
description: "A short description of the document."
---
```

## Contributing Blog Posts

Use `content/blog/<lang>/YYYY-MM-DD-slug.mdx`, where `<lang>` is `en` for
English or `zh` for Chinese. Use the same filename for both languages.
The blog lists posts newest first by `date`.

### Front matter

```yaml
---
title: "Your blog title"
date: "2026-01-01T10:00:00Z"
authors: ["Your Name"]
description: "A short summary of the post."
---
```

## Media

English and Chinese pages share the same files under `public/`.
In MDX, start links to these files with `/` and leave out the folder name `public`.

- Store guide images and videos in `public/docs/<topic>/`. Use the guide
  filename without `.mdx` for `<topic>`.
- Keep blog images and videos in `public/blog/YYYY-MM-DD-slug/`.
  Use a 16:9 image named `cover.svg` for the blog cover.
- Put shared images and logos in `public/images/`.
- Put downloadable files in `public/files/`.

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

Read the Docs automatically builds a preview for PRs that change the website
or documentation. Open the preview from the Read the Docs check on the PR.
