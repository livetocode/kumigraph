# Authentication

By default Kumigraph behaves like Dgraph: whoever reaches `/graphql` may use it, within the rules of `@auth`, and `/admin` looks at the address and at one shared token.
With `-auth`, it also wants to know **who** asks: a program with an API key, or a person or a program with a token of OpenID Connect, such as the ones of Microsoft Entra ID.

This says who may come in, and who may administer. It does not say who sees which data: that is still the job of [`@auth`](GRAPHQL.md), see [below](#with-auth).

- [Start](#start) · [Who may do what](#who-may-do-what) · [Send a request](#send-a-request) · [The file](#the-file)
- [Microsoft Entra ID](#microsoft-entra-id) · [With `@auth`](#with-auth) · [With the relay](#with-the-relay) · [Kubernetes](#kubernetes) · [When it is refused](#when-it-is-refused)

## Start

```yaml
# auth.yaml
apiKeys:
  - id: nightly-refresh
    username: nightly-refresh
    displayName: Nightly refresh
    email: ops@example.com
    keyEnv: KUMIGRAPH_KEY_NIGHTLY
  - id: deploy
    keyEnv: KUMIGRAPH_KEY_DEPLOY
admins: [deploy]
```

```bash
export KUMIGRAPH_KEY_NIGHTLY=$(openssl rand -hex 32) KUMIGRAPH_KEY_DEPLOY=$(openssl rand -hex 32)
kumigraph -db "$DATABASE_URL" -auth auth.yaml
curl -s localhost:8090/whoami -H "X-API-Key: $KUMIGRAPH_KEY_DEPLOY"
```

`/whoami` shows what the server understood: the ID, the names, the email, and whether this one may administer. Start there when something is refused.

## Who may do what

| Addresses | With `-auth` |
|---|---|
| `/graphql`, `/whoami` | Everybody who has an identity. `anonymousGraphQL: true` leaves `/graphql` open |
| `/admin`, `/admin/schema`, `/admin/schema/validate`, `/admin/export`, `/alter`, `/debug/pprof`, and the header `X-Kumigraph-Explain` | The admins, **and** only from the addresses of `-whitelist` |
| `/health`, `/probe/graphql`, `/metrics`, `/dashboard`, `/state`, `/openapi.json` | Everybody, like without it. They have names of types and numbers, but no data. Do not publish them |

An admin is one of these:

- a **superadmin**: a token with the right claim, an API key with `superadmin: true`, or the token of `-admin-token`, which goes on working;
- one of the IDs of `admins`, for people and for programs.

**The addresses.** `-whitelist` does not change: like in Dgraph, only the machine itself may administer unless it says more. When the identity is enough for you, `-no-whitelist` stops looking at the addresses. It has to be said, and the server refuses to start with it when it has neither `-auth` nor `-admin-token`.

## Send a request

| | Header |
|---|---|
| API key | `X-API-Key: ...` |
| Token of `-admin-token` | `X-Dgraph-AuthToken: ...` |
| Token | `Authorization: Bearer ...` |

With several, the first one of this table counts, and the others are not tried.

**Subscriptions.** A browser cannot send headers with a WebSocket: put them in the payload of `connection_init`, `{"Authorization": "Bearer ..."}`. The server closes the connection with the code 4403 when the identity is refused, and when its token expires. The library `graphql-ws` connects again after this code: give it a function as `connectionParams`, that takes a new token.

## The file

```yaml
anonymousGraphQL: false
oidc:
  - issuer: https://login.example.com/realms/main
    audiences: [kumigraph]
    claims:
      id: sub
      username: preferred_username
      displayName: name
      email: email
    superadmin: {claim: realm_access.roles, value: kumigraph-superadmin}
apiKeys:
  - id: nightly-refresh
    keyEnv: KUMIGRAPH_KEY_NIGHTLY
    superadmin: false
admins: [nightly-refresh, 5f0c6d1e-user]
```

- **`issuer`**: exactly the `iss` of the tokens. The server reads `<issuer>/.well-known/openid-configuration`, and there the address of the keys. Both must be in https. For a private certification authority, set `SSL_CERT_FILE`.
- **`audiences`**: the token must be for one of them (`aud`). Without this check, a token made for any other application of your company would open this one.
- **`claims`**: where to find each attribute. The values above are the defaults. Only the ID is required: a program often has no email. A name with dots is also a path in the token: `realm_access.roles`.
- **`superadmin`**: the claim, a text or a list, that must have this value.
- **`apiKeys`**: the file never has the key, only the name of the variable of the environment that does. A key has 32 characters or more. To change one without a cut, add a second entry with another ID, move the clients, then remove the first one.
- **`admins`**: IDs only. A username or an email can change, or be given to somebody else. With several issuers, write `issuer#id`.

Nothing in the file is ignored: a setting that the server does not know stops it when it starts. It reads the file once: start it again after a change.

The tokens must be signed with a public key (RS, PS, ES or EdDSA) and have an end. One minute of difference between the clocks is accepted. The keys of the provider are read again each hour, and when a token has a new one.

The [log](OPERATIONS.md#logs) has the ID as `user`, in the lines about a request. It never has the key, the token, the names nor the email. Each action of the administration is there, and the slow requests. An ordinary query or mutation is not.

## Microsoft Entra ID

```yaml
oidc:
  - issuer: https://login.microsoftonline.com/<tenant id>/v2.0
    audiences: [<client id>]
    claims: {id: oid}
    superadmin: {claim: roles, value: Kumigraph.SuperAdmin}
```

In the [Entra admin center](https://entra.microsoft.com):

1. **App registrations › New registration**, for a single tenant. Note the *Application (client) ID* and the *Directory (tenant) ID*.
2. **Expose an API**: accept the proposed address, `api://<client id>`, and add a scope, for example `access`.
3. **Manifest**: set `requestedAccessTokenVersion` to `2`, in the section `api`. Without it Entra makes tokens of version 1, whose issuer and audience are others, and Kumigraph refuses them.
4. **App roles › Create app role**: value `Kumigraph.SuperAdmin`, for *Both (Users/Groups + Applications)*.
5. **Enterprise applications › your application › Properties**: turn on **Assignment required?**. Otherwise anybody in your tenant, and any program registered there, can get a token, and so use `/graphql`. You can leave it off when another application decides who may ask, and is the only one that [can connect](OPERATIONS.md#who-can-connect).
6. **Enterprise applications › your application › Users and groups**: assign the people, with the role for the superadmins.

For a **program**: give it a registration of its own, and in *API permissions* add an *application permission* of your API, that is an app role, then grant the admin consent. With *Assignment required?*, a program needs a role to get a token: create a second one, such as `Kumigraph.User`, for those that are not superadmins. The program asks for its token with the scope `api://<client id>/.default`.

What to know about these tokens:

- **`oid`** is the ID to use: it is the same in all the applications of the tenant, for people and for programs. `sub` is another one in each application.
- **`preferred_username`** and **`name`** need the scope `profile`. **`email`** is an optional claim, to add in *Token configuration*. They are for display, and can change.
- A token of a program has none of the three. `/whoami` then only shows the ID.
- **`roles`** has the app roles. Prefer them to the groups, which Entra leaves out of the token of somebody who has too many.

This follows the documentation of Microsoft. Kumigraph was tried with the real configuration and public keys of Entra ID, and with tokens of this shape made by a test provider, but not yet with a token of a real tenant.

## With `@auth`

The two do not know each other. `-auth` decides who comes in; the rules of `@auth` go on reading the claims of the token that `Dgraph.Authorization` describes in the schema, in the header that it names. So:

- An API key opens the door, but gives no claim to the rules: a type closed by a rule stays closed. Send the token of the rules too, in its header.
- When the header of the schema is `Authorization`, the same token serves both, if both accept it. If it is another kind of token, send an API key beside it, use `anonymousGraphQL: true`, or name another header in the schema.

## With the relay

Leave `/graphql` open during a [migration](MIGRATION.md): without `-auth`, or with `anonymousGraphQL: true`. The relay sends the headers of the client as they are, but it writes the late writes in its file and sends them again later. The keys and the tokens would be in that file, and a token that expired meanwhile would have its write refused. Close `/graphql` once the relay is gone.

## Kubernetes

```yaml
# the values of the chart
auth:
  config: |
    oidc:
      - issuer: https://login.microsoftonline.com/<tenant id>/v2.0
        audiences: [<client id>]
        claims: {id: oid}
    apiKeys:
      - {id: nightly-refresh, keyEnv: KUMIGRAPH_KEY_NIGHTLY}
    admins: [nightly-refresh]
  existingSecret: kumigraph-keys  # each key of this secret is a variable: KUMIGRAPH_KEY_NIGHTLY
noWhitelist: true  # administer from any address, with an identity
```

The servers start again when the file changes, but not when the secret does.

## When it is refused

| Answer | Why |
|---|---|
| 401 | No key and no token, or one that is not valid. The message says which claim is wrong |
| 403 | The identity is known, but it may not administer |
| 503 | The provider cannot be reached now, so no token can be checked. The API keys go on. The log has the cause |
| 200 with `unauthorized ip address` | The address is not in `-whitelist`, like in Dgraph |

When it starts, the server asks each provider for its keys, and writes an error in the log if it cannot. It starts anyway: the provider may come back.
