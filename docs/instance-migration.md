# Instance migration v1

In Tinyvisor, select an instance and choose **Export instance**. Choose JSON to export its definition and reuse files that are already on the destination, or ZIP to include the entire working directory. An export has a new import ID and retains the name, working directory, script content, auto-start setting and restart policy.

On the destination, open **Import instance** and choose the downloaded file. Tinyvisor uses the original directory by default. To move an instance to a different path or resolve a conflict, use the import dialog. An imported instance is available for normal management, including starting it from the instance view.

The ZIP preserves hidden files, empty directories, file permissions needed for execution and relative symbolic links that resolve inside the working directory. Unsupported entries, external or dangling links and detected file changes fail the export. Use an application-consistent copy when migrating data that changes during export.

## Local imports

Under the Tinyvisor data directory, publish a complete `*.tinyvisor.json` or `*.tinyvisor.zip` to `imports/inbox/` by renaming it from a temporary path on the same filesystem. The watcher processes the file and stores its receipt in `imports/requests/<importId>/receipt.json`. A rejected submission without a receipt produces an adjacent `.error` file. To retry that submission, clear the error file after correcting the input or publish it under a new filename.

For a hand-authored import with an optional companion ZIP, publish a directory containing `instance.json` and the archive named by `archive.file`. A Tinyvisor export bundle is a ZIP containing `instance.json` and `workdir.zip`, with the payload SHA-256 in `archive.sha256`. The file watcher and web upload use the same manifest and transaction.

A v1 manifest has this form:

```json
{
  "version": 1,
  "importId": "example-migration-001",
  "instance": {
    "name": "example",
    "workDir": "/srv/example",
    "content": "exec ./current/example",
    "autoStart": true,
    "restartPolicy": "unless-stopped"
  },
  "directory": "createNew",
  "archive": { "file": "workdir.zip" }
}
```

Use `useExisting` to select a directory that already exists. Omit `archive` to use the selected directory directly or create an empty directory. For a new directory, select a path with an existing parent.

An import pauses when a name, directory, or file requires a decision. Resolve it in the web dialog, or publish `<importId>.decision.json` to the inbox. Include the receipt's `revision` and one or more of the following fields:

| Field | Value |
| --- | --- |
| `name`, `workDir`, `directory` | Select a new name or destination. A changed selection may produce a new preview. |
| `replace` | Confirm replacement of the same-name instance definition. |
| `useSharedDirectory` | Confirm writes to a directory overlapping another registered instance. |
| `files` | Map each conflicting relative path to `keep` or `overwrite`. |
| `skip` | Close the import without applying it. |

Importing the same artifact again returns its receipt. Publish a new import ID for a separate import. Definition changes after a successful import use normal Tinyvisor management.

## HTTP entry points

All endpoints use the API key in `X-Minivisor-Key`.

| Method and path | Result |
| --- | --- |
| `GET /api/scripts/:id/export?format=json` | Download an importable manifest. |
| `GET /api/scripts/:id/export?format=zip` | Download an importable bundle. |
| `POST /api/imports` | Submit JSON, a Tinyvisor ZIP, or multipart fields named `manifest` and optional `archive`. |
| `GET /api/imports` | List import receipts. |
| `GET /api/imports/:id` | Retrieve the receipt for an import. |
| `POST /api/imports/:id/decision` | Apply a decision against a pending receipt and its revision. |
