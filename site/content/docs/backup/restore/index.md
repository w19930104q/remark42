---
title: Restore Backup
---

A native backup import is idempotent. Comments are identified by the site ID, post URL and comment ID. The importer decodes and validates the whole backup before changing the store, then inserts the missing comments in one atomic transaction. A comment whose key already exists is skipped and is never updated, so importing the same file again leaves the site exactly as it was after the first successful import and cannot create duplicate comments. The backup's blocked and verified users, read-only posts and user details are applied with the comments.

Restore, like backup, import and URL migration, is an admin API call. The command signs in with `ADMIN_PASSWD`, and once the password is set it works from any address that can reach the server, so set it only while you need it. Signed-in administrators can make these calls without it. The recommended way to restore from the backup is to run the `restore` command inside the container:

`docker exec -it remark42 remark42 restore -f {backup-filename.gz} -s {your site ID}`

In `docker exec -it remark42 remark42 ...`, the first `remark42` is the container name and the second is the Remark42 binary inside it. The command sends the file to the server over HTTP at `REMARK_URL`, the public address in the container's environment, so the request goes through your reverse proxy and its request size limit. To send it to the server directly, add `--url=http://127.0.0.1:8080`, using the port the server listens on inside the container.

A file name without `/` is looked up in `${BACKUP_PATH}`, `/srv/var/backup` in the container. A name ending in `.gz` is unpacked on the fly.

`-s` must be the site the backup was made from. A backup names its site in the metadata line; where that line has no site, the site of the first comment counts. A backup of another site is refused before anything is changed: the command fails with status 400 and an error naming both sites, and the site given with `-s` keeps its comments, users and posts. A backup whose metadata line names no site is refused the same way when its first comment can't be read for one, and imports into the site given when it has no comments. A malformed comment record or a record for another site fails the whole import before the comment batch is committed; a storage failure rolls the transaction back, so a failed import does not leave a partially imported thread.

The command only submits the job: it prints `completed, status=202` and exits while the server imports the file in the background. The result is in the server's log (`docker logs remark42`): `import request completed` with the number of comments, or a line with `import failed`. A second restore, import or URL migration for the same site is refused with 409 while one is running.

## Repeating an import

A native backup can be imported any number of times. The first import inserts the comments that are missing; later imports find every stable comment key already present and skip those records. Comments added to the destination after the export, or comments already restored from another copy of the same backup, stay untouched.

Imports from Disqus, WordPress and Commento use the external-system migration path and replace the destination site's comments as described in [Migration](https://remark42.com/docs/backup/migration/). [URL migration](https://remark42.com/docs/backup/url-migration/) exports the current site, rewrites its URLs and replaces the comment buckets atomically; that operation uses the replacement path because every record receives a new post URL.
