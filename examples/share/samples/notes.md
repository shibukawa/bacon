# Release notes

- [x] Sessions are in Redis
- [x] Lists of files are cached for a minute
- [ ] Large files are still read from the storage each time

| Service | Keeps |
|---|---|
| `session` | who is logged in, shared links |
| `cache` | lists and small files |
