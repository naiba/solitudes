# Persistent OIDC consent

Each account and client share one consent record. Explicit approval adds scopes to that record. A smaller request leaves the approved set intact. Each token carries only the requested scopes. Token expiry, single-token revocation and logout leave consent intact.

Authorization requires a valid session that meets the requested authentication freshness. Additional scopes and `prompt=consent` require explicit approval. With `prompt=none`, return the appropriate OIDC error whenever the user would need to interact.

After subject and freshness checks, bind the pending request to the account. Commit the request, approved scopes and success audit event together. Denials and failed writes leave consent unchanged.

The authorized applications page lists the account’s durable consents and cumulative scopes for enabled clients. Revoking a grant requires the same account and client pair. Under the client lock, delete the consent, pending requests, access tokens and refresh tokens atomically. Concurrent requests cannot complete a revoked grant. Client and account deletion remove their associated consents.
