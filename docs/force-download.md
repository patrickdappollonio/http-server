# Force Download Extensions

Use `--force-download-extensions` to send files that match an extension or filename as attachments.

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

3. In a configuration file (.http-server.yaml):
```yaml
force-download-extensions:
  - jpg
  - min.js
  - Dockerfile
  - .env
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

- The flag applies to file responses. [Markdown rendered as HTML](directory-listing.md#markdown-support), including direct requests that are eligible for rendering, bypasses the attachment handling.
- The file selected by `--custom-css-file` is excluded so the browser can load the stylesheet.
- Matches are case-insensitive.

## Examples

1. Force download of common media files:
   ```bash
   http-server --force-download-extensions jpg,png,gif,mp4,pdf
   ```

2. Handle minified JavaScript and CSS:
   ```bash
   http-server --force-download-extensions min.js,min.css
   ```

3. Set several extensions in YAML.
   ```yaml
   force-download-extensions:
     - css
     - js
     - png
   ```
