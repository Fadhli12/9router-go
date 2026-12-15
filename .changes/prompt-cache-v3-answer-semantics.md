### Exact prompt-cache answer isolation

- Include answer-affecting request fields in exact-cache identity, including reasoning settings, tool choice, response format, user, metadata, and unknown future body fields. Keep transport and credential fields excluded.
- Separate model, body, and steering namespaces with tagged length-prefixed framing; invalidate prior hash versions and reject malformed trailing JSON.
- Preserve raw reasoning suffixes for cache identity while routing uses normalized combo names. Different suffixes remain isolated and identical requests still hit the cache.
- Verified with prompt-cache race tests, real-router fake-upstream cache isolation and replay tests, the full Go suite, and `go vet`. Deployed as `1.9.19-exp.1-cache-v3.1`; pin persistence is not part of this change.
