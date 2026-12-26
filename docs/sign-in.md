# Sign in

Cellar has one owner. Every method below is another way in for that person, not another account.

| Who | Method |
| --- | --- |
| Owner, in the browser | [SSO](#sso-with-openid-connect), or a [username and password](#username-and-password), or the owner token when neither is configured |
| Owner, over REST or MCP | The owner token from [`cellar bootstrap`](install.md#without-a-password-or-sso) |
| MCP client | [Sign-in through the browser](#mcp-clients), which the owner approves |
| MCP or REST client | A client token created in **Settings**, **Account** |

SSO, the password and MCP sign-in need `CELLAR_PUBLIC_URL`.

## Username and password

Set `CELLAR_USERNAME` and either `CELLAR_PASSWORD` or `CELLAR_PASSWORD_FILE`. There is no minimum length, so choose a long one if Cellar is reachable from the internet. To change it, change the variable and restart, which also ends every session.

After 10 wrong attempts within a minute, counted for everyone together, further attempts get `429` until the minute passes. Someone who keeps guessing can therefore block password sign-in. Open sessions, the owner token and MCP clients are not affected.

## SSO with OpenID Connect

While SSO is configured it is the only way into the web view, and the password is off. Set all of these:

| Variable | Meaning |
| --- | --- |
| `CELLAR_OIDC_ISSUER` | Issuer URL, compared exactly, including any trailing slash |
| `CELLAR_OIDC_CLIENT_ID` | Client ID registered at the provider |
| `CELLAR_OIDC_CLIENT_SECRET` or `CELLAR_OIDC_CLIENT_SECRET_FILE` | Client secret, or a file that holds it |
| `CELLAR_OIDC_USERNAME` or `CELLAR_OIDC_SUBJECT` | The owner, by the `preferred_username` or the `sub` claim. Use the username only with a provider where people cannot change their own |

At the provider, register a confidential client with the authorization code grant, PKCE S256 and the redirect URI `<CELLAR_PUBLIC_URL>/auth/oidc/callback`. Allow the scopes `openid` and, with a username, `profile`. For Authelia:

```yaml
identity_providers:
  oidc:
    clients:
      - client_id: cellar
        client_name: Cellar
        client_secret: '$pbkdf2-sha512$…'   # authelia crypto hash generate pbkdf2 --variant sha512 --random
        authorization_policy: two_factor
        require_pkce: true
        pkce_challenge_method: S256
        redirect_uris: ['https://cellar.example.org/auth/oidc/callback']
        scopes: [openid, profile]
```

If a private authority signed the provider's certificate, point `SSL_CERT_FILE` to that authority's certificate.

**If the provider is down**, open sessions, the owner token and MCP clients keep working. To enter the web view, remove the `CELLAR_OIDC_*` variables and restart: the password or the token form comes back.

A failed sign-in returns to Cellar with one of these codes. The server log has the class of failure, never tokens or the provider's text.

| Code | Cause |
| --- | --- |
| `provider_unavailable` | The provider could not be reached, or its endpoints were not acceptable |
| `invalid_request` | The attempt expired, was reused or came from another browser |
| `access_denied` | The provider refused or the sign-in was cancelled |
| `failed` | The code exchange or the ID token was not valid |
| `not_owner` | The account is not the configured owner |
| `no_owner` | The installation has no owner. The server creates it at startup, so this is not expected |

## Sessions

A password or SSO session lasts 8 hours and is not extended. The browser keeps it in a cookie that is `HttpOnly`, `SameSite=Strict`, limited to the host and, over `https`, `Secure`. The server keeps only a hash, in memory, so a restart ends every session. Signing out of Cellar does not sign you out at the provider.

Requests that use the cookie to change something must come from the public origin. `/mcp` never accepts the cookie.

## MCP clients

With `CELLAR_PUBLIC_URL` set, give the client the address `<CELLAR_PUBLIC_URL>/mcp`:

```sh
claude mcp add --transport http cellar https://cellar.example.org/mcp && claude mcp login cellar
codex mcp add cellar --url https://cellar.example.org/mcp
```

The browser opens Cellar, where the owner sees which application is asking and where it will return, chooses its [access](guide.md#connections-and-access) and allows or refuses it. It can connect as a new client or as an existing one, whose access does not change.

Applications choose their own name and nobody verifies it. Allow a request only right after you start it.

Cellar is its own OAuth 2.1 server, with authorization code and PKCE S256 for public clients and open dynamic registration, which by itself grants nothing. `POST /oauth/register` accepts a single JSON object of at most 64 KiB. Access tokens last one hour and work only at `/mcp`. Refresh tokens last 30 days from their last use and change on each use. Only their hashes are stored. Client ID metadata documents are not supported, because they would make the server fetch addresses chosen by strangers.

## Client tokens

For a client that cannot open a browser, create a token in **Settings**, **Account**, **New client**. It is shown once. Send it as `Authorization: Bearer <token>`. It does not expire; revoke the client to end it.
