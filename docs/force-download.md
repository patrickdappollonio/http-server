# Force Download Extensions

The `--force-download-extensions` flag allows you to specify file extensions or exact filenames that should always be downloaded when accessed through the server, rather than being displayed in the browser.

## Usage

You can specify multiple extensions or filenames in one of these ways:

1. Comma-separated list:
```bash
# Simple extensions
http-server --force-download-extensions jpg,pdf,zip

# Compound extensions
http-server --force-download-extensions min.js,min.css

# Exact filenames (case-insensitive)
http-server --force-download-extensions Dockerfile,.env
```

2. Multiple flag occurrences:
```bash
http-server --force-download-extensions jpg --force-download-extensions min.js
```

3. In a configuration file (.http-server.yaml), as a list or as comma-separated text:
```yaml
force-download-extensions:
  - jpg
  - min.js
  - Dockerfile
  - .env
```
```yaml
force-download-extensions: jpg,min.js,Dockerfile,.env
```

4. As environment variables:
```bash
export FILE_SERVER_FORCE_DOWNLOAD_EXTENSIONS="jpg,min.js,Dockerfile,.env"
```

## How it works

When a client requests a file, the server checks if the file's extension or full filename matches any in the force download list (`--force-download-extensions`). If a match is found, the server adds a `Content-Disposition: attachment; filename="filename.ext"` header to the response. This tells the browser to download the file rather than attempting to display it.

### Supported patterns

- **Simple extensions**: `.jpg`, `.pdf`, `.zip`
  - Matches any file with that extension (case-insensitive)
  - Example: `image.jpg`, `document.PDF`

- **Compound extensions**: `.min.js`, `.bundle.css`
  - Matches the exact extension sequence (case-insensitive)
  - Example: `app.min.js`, `styles.MIN.CSS`

- **Exact filenames**: `Dockerfile`, `.env`
  - Matches files with exactly the same name (case-insensitive)
  - Example: `Dockerfile`, `.env`, `dockerfile`

## Use cases

- Force download of image files instead of displaying them in the browser
- Ensure PDF documents are saved locally rather than opened in the browser
- Handle minified or bundled assets with compound extensions
- Control download behavior for files without extensions like `Dockerfile`

## Limitations

- **Rendered Markdown**: Markdown files that [render as a page](directory-listing.md#markdown-support) won't be affected by this flag, in a directory listing or opened by their own address. Those are the README and index files, or every Markdown file with `--render-all-markdown`. Any other Markdown file follows this flag, and with `--disable-markdown` all of them do.
- **Custom CSS file**: The file configured with `--custom-css-file` is excluded from `--force-download-extensions` so browsers still load it as a stylesheet, while other files with the same extension still follow this flag.
- **Case sensitivity**: All matches are case-insensitive for consistency across different operating systems.

## Examples

1. Force download of common media files:
   ```bash
   http-server --force-download-extensions jpg,png,gif,mp4,pdf
   ```

2. Handle minified JavaScript and CSS:
   ```bash
   http-server --force-download-extensions min.js,min.css
   ```

3. Complex configuration in YAML:
   ```yaml
   force-download-extensions:
     - css
     - js
     - png
   ```
