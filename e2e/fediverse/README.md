# Fediverse interoperability test

`TestFediverseInteropWithGoToSocial` (router/fediverse_interop_test.go) federates with a real GoToSocial server: discovery, follow and accept, articles reaching followers, a public poll with a GoToSocial ballot and a local tally update, a reader voting on a GoToSocial poll by permalink, replies becoming comments, likes, author and reader replies appearing in the thread under their own names, edits, deletion and unfollow. The other direction is covered too: a blog member follows a GoToSocial account (follow request, approval, Accept), receives public and followers-only posts after approval, sends a private message verified by both recipients, replies (the reply appears in the thread and notifies the author, and the author's answer comes back to the reply page), likes, boosts, takes the like back and unfollows. Both servers use HTTPS on 127.0.0.1:443 through a proxy inside the test, with a CA the test creates.

Requirements:

1. `blog.test` and `gts.test` resolve to 127.0.0.1, for example `echo '127.0.0.1 blog.test gts.test' | sudo tee -a /etc/hosts`.
2. The test may bind port 443: run as root, or `sudo sysctl -w net.ipv4.ip_unprivileged_port_start=443`.
3. The pinned GoToSocial release: `export GOTOSOCIAL_BIN=$(e2e/fediverse/install-gotosocial.sh)`.

4. Set `SOLITUDES_TEST_POSTGRES_DSN` to a dedicated PostgreSQL test database.

Run:

```
go test -tags 'fediverse_interop postgres_test' ./router -run TestFediverseInteropWithGoToSocial -count=1 -v
```

The database fixture skips the test if its DSN is missing. Check the verbose output for a completed run.
