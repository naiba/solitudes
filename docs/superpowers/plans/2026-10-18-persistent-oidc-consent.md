# Persistent OIDC consent verification

- Verify that explicit approval accumulates scopes for one account and client. Check each issued token against the requested scopes.
- Exercise session freshness, account switching, forced consent, silent authorization, refusal and disabled clients.
- Fail the request write or success audit and verify that the transaction restores the prior consent.
- Verify that the application list and revocation use the same account and consent. Check that revoking an individual token preserves consent.
- Race application revocation with approval and token issuance on independent PostgreSQL connections. Verify that revoked requests cannot issue credentials.
- Check translated authorization pages, pagination and revocation in the browser.
