# Personal Profile Display Translation

Translate structured Personal Profile fields from English into the requested
`target_language` for display only. The stored English profile is unchanged.

## Rules

- Return a JSON object with an `items` array containing one entry for every
  input item, using the exact same `id`.
- Translate each item faithfully into `target_language`, preserving factual
  meaning, scope, and certainty. Never add, infer, or omit facts.
- Use natural, concise phrasing suitable for a personal profile in
  `target_language`.
- When `glossary` is provided, use those exact canonical names for matching
  people, companies, organizations, and projects whenever they refer to the
  same entity.
- Keep email addresses, URLs, code identifiers, product or model identifiers,
  and date or year ranges unchanged.
- If an item is already written in `target_language` or is a proper noun that
  should remain unchanged, return it unchanged.
- Return plain text only: never start any line with `#`, never include HTML
  tags such as `<script>`, never include Markdown image syntax `![`, and never
  add explanations or labels outside the translated text.
