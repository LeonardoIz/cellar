# Security

## Report a vulnerability

Please report it privately through [GitHub security advisories](https://github.com/LeonardoIz/cellar/security/advisories/new), not in a public issue. Include the version, the steps to reproduce it and what an attacker could do.

Only the latest release receives fixes.

## What to expect from Cellar

- It is made for one owner and agents they trust. An agent with write access can change shared content and open an artifact to anyone with its link. Its changes keep their author and can be undone.
- Private notes are never given to a client, a search provider or the agent context.
- Content is not encrypted at rest. Whoever can read the data volume or a backup can read everything, including the keys of embedding providers. Tokens are stored as hashes.
- Serve it over HTTPS, and artifacts on their own hostname. See [Install and configure](docs/install.md).
