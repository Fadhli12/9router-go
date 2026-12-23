### Fix stream recovery with a one-slot account

- Close the failed upstream response and release its account slot before requesting admission for the retry. Keep the concurrency cap and admission policy unchanged.
- Regression tests cover retry with one slot, refusal when admission is unavailable, and cleanup when the downstream closes during recovery.
