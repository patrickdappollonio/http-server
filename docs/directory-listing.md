# Directory listing support

When a directory contains `index.html` or `index.htm`, `http-server` serves the index file. Otherwise it generates a directory listing. The same [path filters](static-file-server.md) apply to the listing and to direct requests. The server uses URLs under `/_/` for built-in endpoints and listing assets.

![Directory listing](../img/sample-site.png)

### Alternative output formats

Directory listings use HTML by default. The `output` query parameter selects the format.

* `?output=html` renders the HTML page.
* `?output=json` returns a JSON representation of the directory contents.
* `?output=terminal` returns a plain-text table.
* `?output=plain-list` separates names with newlines and appends a slash to directory names.

To get a JSON listing, request the directory URL with `output=json`.

```
GET /example/?output=json
```

The JSON output includes the current path, parent path, and an array of files with their metadata. The JSON and terminal examples show a directory size of `0`. The actual value comes from the filesystem and can vary. It does not measure the total size of the files inside.

```json
{
  "current_path": "/example/",
  "parent_path": "/",
  "files": [
    {
      "name": "subfolder",
      "size": 0,
      "is_directory": true,
      "mod_time": "2023-04-15T09:20:30Z",
      "path": "/example/subfolder/"
    },
    {
      "name": "file.txt",
      "size": 1024,
      "is_directory": false,
      "mod_time": "2023-04-15T10:30:45Z",
      "path": "/example/file.txt"
    }
  ]
}
```

The terminal output displays the same entries in a table.

```
Current directory: /example/
Parent directory: /

Type  Name       Size  Modified
----  ----       ----  --------
DIR   subfolder  0     2023-04-15T09:20:30Z
FILE  file.txt   1024  2023-04-15T10:30:45Z
```

The plain list puts directories first. A name containing a newline spans multiple lines because the server prints names verbatim. Use `?output=json` to parse names reliably in scripts.

```
subfolder/
file.txt
```

An unsupported value returns `400 Bad Request`.

### Disabling directory listing

Use `--disable-directory-listing` to return `404 Not Found` for directories without an HTML index. Direct requests for eligible Markdown files still render as HTML unless you set `--disable-markdown`.

### Title change

The page title can be changed with the `--title` option (or one of the available options via environment variables or configuration file). The default value is `HTTP File Server`, but you can change it to whatever you want.

### Hiding developer links

Use `--hide-links` to hide the project links in the header and footer.

### File highlighting

`http-server` includes support for highlighting files in the UI. Useful when you want to direct the end user's attention toward one or more files being shown via the directory listing feature. To "highlight" a file, `CTRL+Shift+Click` (or `CMD+Shift+Click` on macOS) on the file name in the UI. This will add a URL parameter with the files selected and you can share this URL with end users.

Several file extensions include custom icons. More icons can be added provided the Icon Font in use, [Font Awesome](https://fontawesome.com/), supports the icon. If you see a generic file icon and you would like to have an extension to include a custom icon from Font Awesome, please [open an issue](https://github.com/patrickdappollonio/http-server/issues/new).

When file highlighting is in use, Markdown title anchors are not supported, and viceversa.

### Markdown support

HTML directory listings can include a `README`, `readme`, or `index` file with a `.md` or `.markdown` extension. The server displays the rendered Markdown below the listing by default. Use `--markdown-before-dir` to put it above the listing or `--hide-files-in-markdown` to hide the file table on HTML listing pages.

A direct request for one of these files also renders it as a standalone page. Other Markdown files are served as source unless you set `--render-all-markdown`. Set `--disable-markdown` to turn off rendering both in directory listings and on direct requests. The [force-download setting](force-download.md) applies when the server sends the file itself.

The renderer supports CommonMark and GitHub Flavored Markdown features such as tables and task lists, along with heading anchors, fenced code, and Mermaid diagrams. It can display relative links and images as well as external links and images.

> [!WARNING]
> The renderer includes raw HTML in the page. Enable Markdown rendering only for content from authors you trust to publish HTML on the same site.

#### Image alignment

To align a Markdown image, add one of these fragments to the end of its URL.

* `#align-left` to align the image to the left
* `#align-right` to align the image to the right
* `#align-center` to center the image

With `#align-left` or `#align-right`, text can flow around the image.

#### Mermaid diagrams

`http-server` supports Mermaid diagrams. Create a code block with the `mermaid` language, and the diagram will be rendered as an SVG image. Rendering happens client-side, and the Mermaid library (found in [`internal/server/assets`](../internal/server/assets)) is loaded only if a Mermaid code block is found.

### Markdown banner

Use `--banner` to display a short notice beneath the page header. The banner accepts inline Markdown, including links, emphasis, and inline code. The renderer removes line breaks and prevents raw HTML from running in the banner.

```bash
http-server --banner '**Information:** Documents below are provided as-is, with no guarantees. For more information, see our [help page](https://www.example.org).'
```

![Markdown banner](../img/banner.png)

### CORS support

Use `--cors` to allow cross-origin reads of listing responses. See [CORS requests](cors-requests.md).

### Air-gapped environment

The binary bundles listing styles, icons, scripts, and the Roboto and Roboto Mono fonts. The bundled fonts cover Cyrillic, Cyrillic Extended, Greek, Greek Extended, Latin, Latin Extended, and Vietnamese. External resources referenced in your own Markdown or HTML still require access to their origin.
