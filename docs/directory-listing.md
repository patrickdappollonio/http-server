# Directory listing support

If the directory does not contain any `index.html` or `index.htm` file, the `http-server` will render a directory listing page, which will list all the files and folders in the directory, excluding `http-server`'s configuration files.

Old versions of this program would render the contents in the `/html` folder, however, this was changed to a more dynamic approach, since `/html` was not a cross-platform suitable configuration value.

To allow for directory listing mode, folders cannot contain a folder called `_` (underscore). `http-server` reserves underscore folders for the directory listing mode and its assets.

An example of what the directory listing page looks like is below:

![Directory listing](../img/sample-site.png)

### Alternative output formats

By default, directory listings are rendered as HTML pages. You can request a specific format using the `output` query parameter:

* `?output=html` - Returns the HTML directory listing page (default; case-insensitive)
* `?output=json` - Returns a JSON representation of the directory contents
* `?output=terminal` - Returns a terminal-friendly tabular representation of the directory contents
* `?output=plain-list` - Returns a minimal list of filenames with directories having trailing slashes

For example, to get a JSON listing of a directory:
```
GET /example/?output=json
```

The JSON output includes the current path, parent path, and an array of files with RFC 3339 `mod_time` timestamps:
```json
{
  "current_path": "/example/",
  "parent_path": "/",
  "files": [
    {
      "name": "file.txt",
      "size": 1024,
      "is_directory": false,
      "mod_time": "2023-04-15T10:30:45Z",
      "path": "/example/file.txt"
    },
    {
      "name": "subfolder",
      "size": 4096,
      "is_directory": true,
      "mod_time": "2023-04-15T09:20:30Z",
      "path": "/example/subfolder/"
    }
  ]
}
```

The terminal output provides a formatted tabular listing with RFC 3339 timestamps:
```
Current directory: /example/
Parent directory: /

Type  Name       Size  Modified
----  ----       ----  --------
FILE  file.txt   1024  2023-04-15T10:30:45Z
DIR   subfolder  4096  2023-04-15T09:20:30Z
```

For directory entries, `size` is the filesystem's directory metadata size (for example, `4096` bytes on ext4), not `0` and not the sum of the directory's contents.

The plain-list output provides a minimal list of files and directories, with directories being at the top and having a trailing slash:

```
subfolder/
file.txt
```

If an unsupported format is specified, the server will return a 400 Bad Request error with a message indicating the supported formats.

### Disabling directory listing

If you want to disable the directory listing feature, you can use the `--disable-directory-listing` option (or one of the available options via environment variables or configuration file). This will prevent the directory listing page from showing up, and instead, the user will see a `404 Not Found` error.

Disabling directory listing also disables directory-index README rendering on listing pages. Direct requests to `README.md`, `README.markdown`, `readme.md`, `readme.markdown`, `index.md`, and `index.markdown` still render as HTML unless `--disable-markdown` is set or the file is larger than 16 MiB. Other direct `.md` and `.markdown` requests render as HTML only when `--render-all-markdown` is enabled (and `--disable-markdown` is not set) and the file is 16 MiB or smaller.

### Title change

The page title can be changed with the `--title` option (or one of the available options via environment variables or configuration file). The default value is `HTTP File Server`, but you can change it to whatever you want.

### Hiding developer links

While I would appreciate you leaving the links to this repository, I understand it's not often the case these can be kept. To hide the links, use the `--hide-links` option (or one of the available options via environment variables or configuration file).

### File highlighting

`http-server` includes support for highlighting files in the UI. Useful when you want to direct the end user's attention toward one or more files being shown via the directory listing feature. To "highlight" a file, `CTRL+Shift+Click` (or `CMD+Shift+Click` on macOS) on the file name in the UI. This will add a URL parameter with the files selected and you can share this URL with end users.

Old versions of `http-server` required only using `CTRL` (or `CMD`) and clicking for highlighting, however, this was changed to avoid conflicts with the browser's default behavior of opening the file in a new tab.

Several file extensions include custom icons. More icons can be added provided the Icon Font in use, [Font Awesome](https://fontawesome.com/), supports the icon. If you see a generic file icon and you would like to have an extension to include a custom icon from Font Awesome, please [open an issue](https://github.com/patrickdappollonio/http-server/issues/new).

When file highlighting is in use, Markdown title anchors are not supported, and viceversa.

### Markdown support

When working as a directory listing tool, if the directory contains a `README.md`, `README.markdown`, `readme.md`, `readme.markdown`, `index.md`, or `index.markdown` file, it will be rendered as HTML and displayed on the directory listing page. You can choose to render the Markdown contents before or after the directory listing section: by default, it renders _after_ the directory listing. To render it _before_, use `--markdown-before-dir`.

The goal of this feature is to quickly provide the option for site operators to provide instructions to end users in the form of a document. You can combine the markdown rendering feature with the file highlighting feature to direct the end user's attention to specific files too, for example.

When using markdown, consider:

* **Features**
  * CommonMark and GitHub Flavored Markdown are supported
  * Mermaid diagrams are supported, and the diagram is rendered centered in the page
  * Code fences are supported
  * Headings will include anchors to quickly jump to the given content
  * Links to files within the directory being printed are also supported
  * Images loaded from the directory in use are supported, as well as 3rd party images
* **Limitations**
  * Raw HTML and dangerous URL schemes (`javascript:`, `vbscript:`, `file:`, and `data:` except embedded `data:image/(png|gif|jpeg|webp);base64,...` images) are omitted by default, with raw HTML replaced by `<!-- raw HTML omitted -->`. See [Raw HTML](#raw-html) to allow raw HTML.
  * Text inside a Mermaid diagram is not filtered by `http-server`. See [Mermaid diagrams](#mermaid-diagrams).
  * Code fences' syntax highlighting is not supported
  * Title anchors are not supported when file highlighting is in use, and viceversa
  * Direct links to `README.md`, `README.markdown`, `readme.md`, `readme.markdown`, `index.md`, and `index.markdown` render as HTML unless `--disable-markdown` is set. Direct links to other `.md` and `.markdown` files are served as raw files by default; pass `--render-all-markdown` to render them as HTML (unless `--disable-markdown` is set).
  * Markdown rendering has a 16 MiB size cap. Files larger than 16 MiB skip inline directory README rendering, and direct requests for them fall back to plain file serving (where `--force-download-extensions` applies).
  * Markdown files that are rendered as HTML (directory-index READMEs, direct README/index Markdown files, and any `.md`/`.markdown` file when `--render-all-markdown` is enabled, up to 16 MiB) are not affected by `--force-download-extensions`, because they are rendered before the file serving logic runs.

#### Raw HTML

`--markdown-allow-html` (or `MARKDOWN_ALLOW_HTML=true`, or `markdown-allow-html: true` in the configuration file) keeps raw HTML and any link address in rendered Markdown files. Use it only when everyone who can write Markdown files in the served directory is trusted, because those files can then run scripts in visitors' browsers.

This flag affects rendered Markdown only. Ordinary `.html` files and other files a browser renders as a page, such as `.svg`, are served as written and can still run scripts.

#### Image alignment

Because raw HTML is omitted by default, `http-server` supports Markdown image alignment. To use it, update the image URL in Markdown to end with one of the following:

* `#align-left` to align the image to the left
* `#align-right` to align the image to the right
* `#align-center` to center the image

If you don't specify an alignment, the image will be set to its own paragraph block. This is different than `#align-left` since this will make the image "float" to the left instead, making the text surround the image.

#### Mermaid diagrams

`http-server` supports Mermaid diagrams. Create a code block with the `mermaid` language, and the diagram will be rendered as an SVG image. Rendering happens client-side, and the Mermaid library (found in [`assets`](../assets)) is loaded only if a Mermaid code block is found.

`http-server` passes diagram text directly to Mermaid in the browser with Mermaid's default settings and does not filter HTML inside diagrams. The bundled release is Mermaid `11.17.2`, which includes fixes for the GitHub security advisories affecting earlier 11.x releases (including script execution from diagram text). Advisories found in Mermaid later apply until the bundled file is updated; `--disable-markdown` turns diagram rendering off.

### Markdown banner

Another utility to draw attention to specific details is the "banner" feature. In short, it's a yellow stripe that appears right below the page header (the blue one) and allows you to provide a message that shows centered in the stripe. This is useful for providing a warning or a notice to end users.

The message is configured with `--banner`, and it supports a very basic Markdown: only links, bold and italic are supported.

For example, the following command:

```bash
http-server --banner '**Information:** Documents below are provided as-is, with no guarantees. For more information, see our [help page](https://www.example.org).'
```

Will render the following banner:

![Markdown banner](../img/banner.png)

Only a very limited subset of Markdown is supported including bold, italic and links. Paragraphs are removed. The `banner` feature is meant to be used for simple messages. If you need more complex messages, consider using the Markdown rendering feature instead.

### CORS support

`http-server` supports CORS, which means you can use it to serve files to other domains. This is done by setting the `Access-Control-Allow-Origin` header to `*`. See [CORS requests](./cors-requests.md) for more information.

### Air-gapped environment

`http-server` is self-contained. Previous versions will load specific assets from the web, which made them unsuitable for environments with no internet access or in corporate environments. Starting from version `v2`, all assets are bundled with the binary, and the `http-server` will not load any external assets.

Behaviour-wise, this allows for custom icons in directory listing mode, as well as using the "Roboto" and "Roboto Mono" fonts to render the UI and potential markdown files. For these fonts, the following charsets are supported: `cyrillic`, `cyrillic-ext`, `greek`, `greek-ext`, `latin`, `latin-ext`, and `vietnamese`.
