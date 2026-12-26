- Manual calls to the eBUS instance's `invoke` method require explicit intent.
  A read-only call needs a classified read. A mutation requires confirmation
  and an idempotency key and uses the instance's admitted source. Matching
  retries replay the successful result within the existing retry window.
