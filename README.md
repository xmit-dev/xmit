# xmit CLI

Upload and download sites with [xmit](https://xmit.co).

## Install with Go

```sh
go install github.com/xmit-dev/xmit@latest
```

## Usage

```
$ xmit set-key
$ xmit example.com dist/
```

or:

```
$ XMIT_KEY=… xmit example.com dist/
```

Download the latest upload or select one by ID.

```
$ xmit download example.com dist/
$ xmit download example.com@17 dist/
```

Downloads reuse matching local files and fetch each missing part once.
The CLI groups similar files into Zstandard-compressed batches and checks
their hashes before writing them. Set `DOWNLOAD_PARALLELISM` to change the
maximum number of concurrent requests (default 3).
