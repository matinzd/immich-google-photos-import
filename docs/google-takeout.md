# Requesting Your Google Photos Data (Google Takeout)

## 1. Export from Google Takeout

1. Go to [Google Takeout](https://takeout.google.com/) and sign in to your Google account.
2. Under **Select data to include**, click **Deselect all**.
3. Scroll down and check **Google Photos**.
   - Click **All photo albums included** if you only want specific years or albums. For a complete migration (including all albums and chronological folders), leave everything selected.
4. Scroll to the bottom and click **Next step**.
5. Configure the export options:
   - **Destination**: **Send download link via email** (or your preferred cloud drive).
   - **Frequency**: **Export once**.
   - **File type**: `.zip` is recommended (allows direct random-access uploads without spooling), though `.tgz` is also fully supported.
   - **File size**: Choose `10 GB` or `50 GB` to minimize the number of archive parts you need to download. Multi-part archives and ZIP64 (>2 GB) are handled automatically.
6. Click **Create export**. Google will email you when the archive(s) are ready (from a few minutes up to a few days for large libraries).
7. Download **all** archive parts (e.g. `takeout-...-001.zip`, `takeout-...-002.zip`, ...) into a single folder.
   - **Do not extract them** — `immich-google-photos-import` reads `.zip` and `.tgz`/`.tar.gz` parts directly.
   - **Pass all parts together** in one run so photos, sidecar `.json` files, albums, and Live Photos split across different parts are matched accurately.

## 2. Create an Immich API Key

1. Open your Immich web UI and go to **Account Settings → API Keys → New API Key**.
2. If using scoped permissions, grant:
   - `user.read`
   - `asset.upload`
   - `asset.update`
   - `album.read`
   - `album.create`
   - `albumAsset.create`
   - `stack.create`
3. Export your server URL and API key as environment variables (preferred over `--api-key`, which is visible in process listings):

```bash
export IMMICH_URL="https://photos.example.com"
export IMMICH_API_KEY="your-immich-api-key"
```
