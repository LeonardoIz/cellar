# Back up and move data

Everything is in the `/data` volume: a SQLite database and the artifact files. Do not copy the volume while the server runs. Use the commands below, which take a consistent snapshot.

| Command | Use | Server |
| --- | --- | --- |
| `backup -out DIR` | Copy everything | May keep running |
| `restore -in DIR` | Verify a backup and copy it into an empty volume | Stopped |
| `export -project SLUG -out DIR [-include-notes]` | Write one project as a bundle | May keep running |
| `verify-bundle -in DIR` | Check a bundle | Not needed |
| `import -in DIR -project SLUG [-include-notes]` | Import a bundle | Stopped |
| `import-markdown -in FILE -project SLUG -type note\|document [-title T]` | Add one Markdown file | Stopped |

Output directories must not exist yet. Cellar does not schedule, rotate or encrypt backups, or copy them to another machine.

## Back up

With the supplied `compose.yaml`, which mounts a `backup` volume:

```sh
docker compose exec cellar ct run cellar -- cellar backup -out /backup/2027-01-15
```

**Treat a backup like the live database.** It holds private notes, token hashes and the keys of embedding providers. It does not hold the environment, so keep your `.env` too. Copy backups to another machine.

## Restore

Restore into a new, empty volume with the version of Cellar that made the backup or a later one. The command checks every file before it finishes and never changes the backup.

```sh
docker volume create cellar-restored
docker run --rm --network none --user 1000:1000 --entrypoint /usr/bin/cellar \
  -v cellar_backup:/backup:ro -v cellar-restored:/data \
  ghcr.io/leonardoiz/cellar:0.4.1 restore -in /backup/2027-01-15 -data /data
```

Compose adds the name of the project to its volumes: check yours with `docker volume ls`. Then start Cellar with the restored volume and the same environment. Owner and client tokens keep working.

If a restore is interrupted, discard that volume and start again with a new one. Try a restore from time to time: a backup you have never restored is not proven.

## Move one project

A bundle is a directory with every revision as Markdown, its metadata as JSON, and the artifacts. It never holds credentials.

```sh
# On the source, with a volume mounted at /bundles
docker exec cellar ct run cellar -- cellar export -project harbor-survey -out /bundles/survey

# On the target, with its server stopped
docker run --rm --network none --user 1000:1000 --entrypoint /usr/bin/cellar \
  -v cellar_data:/data -v cellar-bundles:/bundles:ro \
  ghcr.io/leonardoiz/cellar:0.4.1 import -in /bundles/survey -project harbor-survey -data /data
```

Entries of other projects that this one cites do not travel, and `export` says how many there are. Where the bundle is imported, those citations keep the title and the name of the project, but cannot be opened. 0.2.0 cannot import such a bundle.

A bundle with an entry that is, or was, historical, or that cites artifacts, can only be imported by 0.4.0 or later. A cited artifact that had been deleted is not in the bundle: the citation keeps its filename and shows as not available.

Private notes travel only with `-include-notes` on both sides. Clients of the source appear on the target as revoked clients, to keep the names of the authors. Artifact pages become private and get new addresses. Importing the same bundle again only brings back its artifacts that you had moved to the trash, and a newer bundle adds its new revisions without touching what you edited.

## Import a Markdown file

```sh
docker run --rm --network none --user 1000:1000 --entrypoint /usr/bin/cellar \
  -v cellar_data:/data -v "$PWD/notes:/in:ro" \
  ghcr.io/leonardoiz/cellar:0.4.1 import-markdown -in /in/plan.md -project harbor-survey -type note -data /data
```

`note` is private and `document` is shared with every client. The file must be UTF-8, at most 256 KiB and not behind a symbolic link.
