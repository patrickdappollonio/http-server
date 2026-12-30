# Directory listing support

If the directory does not contain any `index.html` or `index.htm` file, the `http-server` will render a directory listing page, which will list all the files and folders in the directory, excluding `http-server`'s configuration files.

Old versions of this program would render the contents in the `/html` folder, however, this was changed to a more dynamic approach, since `/html` was not a cross-platform suitable configuration value.

To allow for directory listing mode, folders cannot contain a folder called `_` (underscore). `http-server` reserves underscore folders for the directory listing mode and its assets.

An example of what the directory listing page looks like is below:

![Directory listing](../img/sample-site.png)

### Alternative output formats

By default, directory listings are rendered as HTML pages. However, you can request alternative formats using the `output` query parameter:

* `?output=json` - Returns a JSON representation of the directory contents
* `?output=terminal` - Returns a terminal-friendly tabular representation of the directory contents
* `?output=plain-list` - Returns a minimal list of filenames with directories having trailing slashes

For example, to get a JSON listing of a directory:
```
GET /example/?output=json
```

The JSON output includes the current path, parent path, and an array of files with their metadata:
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
      "size": 0,
      "is_directory": true,
      "mod_time": "2023-04-15T09:20:30Z",
      "path": "/example/subfolder/"
    }
  ]
}
```

The terminal output provides a formatted tabular listing suitable for terminal display:
```
Current directory: /example/
Parent directory: /

Type  Name       Size  Modified
----  ----       ----  --------
FILE  file.txt   1024  2023-04-15T10:30:45Z
DIR   subfolder  0     2023-04-15T09:20:30Z
```

The plain-list output provides a minimal list of files and directories, with directories being at the top and having a trailing slash:

```
subfolder/
file.txt
```

In both of these outputs, control characters in names, such as a new line, are written in escaped form (for example `\n` or `\x1b`).

If an unsupported format is specified, the server will return a 400 Bad Request error with a message indicating the supported formats.

### Disabling directory listing

If you want to disable the directory listing feature, you can use the `--disable-directory-listing` option (or one of the available options via environment variables or configuration file). This prevents the directory listing page from showing up: directories without an index file return `404 Not Found`, or the `--custom-404` page (with `--custom-404-code`, if set).

Disabling directory listing does not turn off the [Markdown rendering feature](#markdown-support): Markdown files opened by their own address still render as described there. To turn that off too, add `--disable-markdown`.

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

When working as a directory listing tool, if the directory contains a `README.md`, `readme.md` or `index.md` file (either with `.md` or `.markdown` extension), it will be rendered as HTML and displayed on the directory listing page. You can choose to render the Markdown contents before or after the directory listing section: by default, it will render _after_ the directory listing. To render it _before_ you can use `--markdown-before-dir`.

Those same files also render when a visitor opens them by their own address, such as `/docs/README.md`. Any other Markdown file is served as plain Markdown text, unless `--render-all-markdown` is set, which renders every `.md` and `.markdown` file opened by its address. Files that are too large or too complex are not rendered: see [Limits](#limits).

`--disable-markdown` turns off all of the above, even when `--render-all-markdown` is also set: Markdown files are then served like any other file.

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
  * Raw HTML within markdown files is left out by default, with `<!-- raw HTML omitted -->` in its place. See [Raw HTML](#raw-html) to allow it
  * Text inside a Mermaid diagram is not checked by `http-server`. See [Mermaid diagrams](#mermaid-diagrams)
  * Links and images whose address could run a script, such as `javascript:`, are kept without their address. This also applies to `file:` and `data:` addresses, except for embedded PNG, GIF, JPEG and WebP images
  * Code fences' syntax highlighting is not supported
  * Title anchors are not supported when file highlighting is in use, and viceversa
  * Markdown files that render as a page won't be affected by the `--force-download-extensions` flag since they're rendered as HTML before the file serving logic is applied.

#### Limits

A Markdown file is rendered only up to a size of 128 KB. Set another size with `--markdown-max-size` (or `MARKDOWN_MAX_SIZE`, or `markdown-max-size` in the configuration file), as a number alone or followed by `B`, `K`, `M` or `G`, as in `--markdown-max-size 512K`. A bigger size lets a single file use more memory and processor time. With `0`, every Markdown file that isn't empty is served as text.

A small file can also take a lot of work, so there are more limits:

| Limit | With the default size | With another size |
| --- | --- | --- |
| Table cells, over all tables | 100,000 | in proportion |
| Size of the rendered page | 8 MB | in proportion |
| Lines, counted once for their own text, once more for each quote or footnote they are in, and twice more for each list or callout | 500,000 | in proportion |
| Lines in one paragraph. Tables with more rows are fine, unless their first line starts with `[` | 10,000 | the same |
| References to footnotes | 10,000 | the same |
| Escaped pipes (`\|`) in tables | 2,000 | the same |
| Levels of nested quotes, lists, callouts or footnotes | 40 | the same |
| Time to render | 3 seconds | the same |

A file over any of them is served as Markdown text, like any other file, when a visitor opens it by its address. A directory listing leaves it out and shows the files only. With `--hide-files-in-markdown`, which hides the files, such a listing shows neither. Each such request logs a warning that says which limit the file is over.

The time can run over by a second or so, or more on a slow processor. It depends on how busy the computer is, so the server renders a file that ran out of time again when a visitor asks for it more than 10 seconds later. Until then visitors get what they would for a file over any other limit, and browsers are told not to keep the text.

The server keeps a rendered page, or which other limit a file is over, for up to a minute, and shares it among all visitors. A change to the file shows at once.

To keep memory use low, the server renders only a few files at once, and visitors wait up to 5 seconds for the turn of theirs. It also adds no more pages over 256 KB while the ones that visitors are downloading take 64 MB in total, or in proportion with another size. In both cases, visitors get what they would for a file over a limit, and the warning says that the server is busy. The next visit can get the page again. If untrusted people can add files to the served folder, several heavy Markdown files opened repeatedly can keep other folders' READMEs from rendering while those requests continue. Use `--disable-markdown` in that setup if you do not want Markdown rendering at all.

#### Raw HTML

`--markdown-allow-html` (or `MARKDOWN_ALLOW_HTML=true`, or `markdown-allow-html: true` in the configuration file) keeps raw HTML and any link address in rendered Markdown files. Use it only when everyone who can write Markdown files in the served folder is trusted: they can then run scripts in the browser of whoever opens the page.

This only covers Markdown. Ordinary `.html` files in the served folder are served as they are and can still run scripts, and so can other files a browser opens as a page, such as `.svg`.

#### Image alignment

Since raw HTML is left out by default, `http-server` supports Markdown image alignment. To use it, update the image URL in Markdown to end with one of the following:

* `#align-left` to align the image to the left
* `#align-right` to align the image to the right
* `#align-center` to center the image

If you don't specify an alignment, the image will be set to its own paragraph block. This is different than `#align-left` since this will make the image "float" to the left instead, making the text surround the image.

#### Mermaid diagrams

`http-server` supports Mermaid diagrams. Create a code block with the `mermaid` language, and the diagram will be rendered as an SVG image. Rendering happens client-side, and the Mermaid library (found in [`internal/server/assets`](../internal/server/assets)) is loaded only if a Mermaid code block is found.

The text of a diagram is not filtered by `http-server`: it is handed as written to Mermaid in the visitor's browser, with Mermaid's default settings, and Mermaid decides what to do with any HTML in it. The bundled release is Mermaid 11.17.2. It has the fixes for the security advisories GitHub lists for earlier 11.x releases, which include diagram text running a script. Diagrams that ran a script in Chromium with the release bundled before no longer do, and a diagram that asked for a looser security level for itself did not get one.

A problem found in Mermaid later applies to these pages until the bundled file is updated. If that matters for the people who can write Markdown files in the served folder, `--disable-markdown` is the only way to turn diagrams off.

### Markdown banner

Another utility to draw attention to specific details is the "banner" feature. In short, it's a yellow stripe that appears right below the page header (the blue one) and allows you to provide a message that shows centered in the stripe. This is useful for providing a warning or a notice to end users.

The message is configured with `--banner` (up to 1,000 characters), and supports a small subset of inline Markdown: bold, italic, links, autolinks, and inline code.

For example, the following command:

```bash
http-server --banner '**Information:** Documents below are provided as-is, with no guarantees. For more information, see our [help page](https://www.example.org).'
```

Will render the following banner:

![Markdown banner](../img/banner.png)

Line breaks in the banner text are replaced with spaces, so the message renders as a single paragraph. The `banner` feature is meant to be used for simple messages. If you need more complex messages, consider using the Markdown rendering feature instead.

### CORS support

`http-server` supports CORS, which means you can use it to serve files to other domains. This is done by setting the `Access-Control-Allow-Origin` header to `*`. See [CORS requests](./cors-requests.md) for more information.

### Air-gapped environment

`http-server` is self-contained. Previous versions will load specific assets from the web, which made them unsuitable for environments with no internet access or in corporate environments. Starting from version `v2`, all assets are bundled with the binary, and the `http-server` will not load any external assets.

Behaviour-wise, this allows for custom icons in directory listing mode, as well as using the "Roboto" and "Roboto Mono" fonts to render the UI and potential markdown files. For these fonts, the following charsets are supported: `cyrillic`, `cyrillic-ext`, `greek`, `greek-ext`, `latin`, `latin-ext`, and `vietnamese`.
