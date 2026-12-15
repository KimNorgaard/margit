---
name: spec
description: Write or update a specification in docs/spec/. Use when a change alters a format, bucket key, protocol or guarantee that a spec describes, when a change builds something a spec marks as not specified yet, or when asked to write a spec.
---

# Writing a margit spec

The specs in `docs/spec/` describe margit's protocols, formats and guarantees, independent of the code.
They read like a series of RFCs written by a careful engineer, in the way Dennis Ritchie wrote the Unix papers or Bryan Cantrill writes about systems.

## Steps

1. Find every spec the change touches.
   Search `docs/spec/` for the object keys, protobuf messages, headers and status codes involved, and search case-insensitively for "not specified yet" lines the change makes false.
1. Read the accepted ADRs, the protobuf definitions in `pkg/api/` and the code for the behavior you describe.
   The spec states what the code does.
   Where the code and an ADR disagree, stop and ask.
1. Update the spec in the same change as the code.
   A new area gets a new numbered spec, added to the series table in Spec 1.
1. Set `Updated:` to today in every spec you change.
1. Update the rows in the [traceability matrix](../../../docs/traceability/README.md) for every MUST or MUST NOT line you add, remove or rewrite.
1. When the change alters a rule of the commit protocol, compaction, garbage collection or cache reads, update the model in [model/](../../../model/README.md) and run `just model`.
   The ADR that introduced it lists what the model leaves out.
1. Check each fact against the code before finishing.
   Leave out anything you couldn't check, and list it in the pull request body.
1. Run `just mdlint`.

When another model drafts the text, give it the sections from "Voice" to "Banned" and the facts you gathered, and ask for the Markdown document only.
Steps 5 to 7 stay with you.

## Voice

- Write like a person who built the thing and respects the reader's time.
  Plain, exact and unhurried.
  Confident where the design is settled, candid where it isn't.
- Explain why.
  A requirement without its reason is half a requirement.
  The reasons are often failures, so say which failure a rule prevents.
- "We" is fine for the authors' decisions ("We never reuse a key, because...").
  Address implementers in the third person ("A writer MUST...").
- Dry understatement is welcome, sparingly, where it is natural.
  An occasional short aside is fine.
  Never cute, never breathless, never salesy.
- No figurative language, such as metaphors, analogies or similes.
  Say what the system does.
- Concrete beats abstract.
  Name the object key, the header, the field, the status code.
- Short declarative sentences.
  Subject, verb, object.
  Turn nouns made from verbs back into verbs ("the writer reads the manifest back", not "a read-back of the manifest is performed").

## Voice, by example

The reader is an engineer who will implement or operate this, and who has been burned before.
Write the way you would explain the design to that person at a whiteboard, then tighten it.

- Lead every section with a few sentences of prose that say what is going on and why.
  Tables and requirement lists come after, as reference.
  A section that is only a table or only a list of MUSTs is unfinished.
- Prefer the short word and the short sentence, but vary the rhythm.
  Two short sentences, then a longer one that carries the reason, reads like a person.
- Definitions are one plain sentence.
  Put detail where the term is used, not in the glossary.
- State a consequence plainly when it is uncomfortable.
  ("If the reply is lost, the writer doesn't know whether it won. Neither does anyone else, until they read the manifest.")

Too flat (don't):

> Separating the name from the repository ID means renaming or transferring a repository changes name objects without copying packs or WAL entries.
> Object stores do not offer multi-object transactions, so routing every state change through one key lets a single `If-Match` CAS commit multiple ref updates, a new pack pair, and a signed WAL entry atomically.

Right (do):

> A name is a pointer.
> The repository lives under an ID that never changes, so renaming it rewrites one small object and copies nothing.
>
> Object stores have no transactions.
> They have one operation that is nearly as good, a write that succeeds only if the object is still the version you read.
> margit is built on that.
> Each repository has exactly one object that ever changes, its manifest, and a change becomes real at the moment the manifest is replaced.

## What this series is and isn't

- It specifies protocols, formats and guarantees.
  It is independent of the implementation.
  Never mention Go packages, Go types, function names, file paths in the source tree, or test names.
  Protobuf message and field names, object keys, HTTP methods and headers, and git commands are part of the protocol and are fine.
- It is normative.
  Use the requirement keywords of BCP 14 (RFC 2119, RFC 8174) in capitals, MUST, MUST NOT, SHOULD, SHOULD NOT and MAY, where a requirement is meant.
  Don't sprinkle them into explanation.
- Parts that aren't designed or built yet get a short subsection or sentence that says "Not specified yet." and, at most, one sentence on what will go there.
  Don't speculate beyond that.

## Format

- Markdown that passes `just mdlint`.
  Semantic line breaks, exactly one sentence per line.
  A list item's continuation lines are indented to the item's text, nested lists are indented 4 spaces, and every ordered item is numbered `1.`.
- Start with the title as `# N. Title`, followed by this status block:

  ```markdown
  # N. Title

  - Status: draft
  - Updated: YYYY-MM-DD
  ```

  Then an "Abstract" section of two to four sentences.
- Number sections `## 1. Introduction`, `### 1.1. ...`, as RFCs do.
- Tables for field layouts and outcome tables.
- Mermaid diagrams where a sequence or a structure is easier to see than to read: `sequenceDiagram` for exchanges over time, `flowchart` for decisions.
  Keep diagrams small, 4 to 10 participants or nodes.
  Quote mermaid labels that contain punctuation, and write `<` and `>` inside flowchart labels as `#lt;` and `#gt;`.
- Refer to other documents in the series by number and title, linked: `[Spec 5, The write-ahead log](05-wal.md)`.
  Refer to ADRs as `[ADR 0010](../adr/0010-wal-write-path.md)` only when a reader wants the history of a decision.
- End with a "References" section.

## Banned

- Semicolons and em dashes or en dashes.
  Use two sentences, or a comma, or parentheses.
- A colon that joins two clauses in prose.
  In prose, a colon may only introduce a list or a code block.
  Metadata lines such as `Status: draft` and protocol literals such as `If-Match: <etag>` are fine.
- Rhetorical questions.
  "Not X, but Y" constructions used for rhythm.
  Summary sentences at the end of a section.
- These words: robust, seamless, leverage, crucial, comprehensive, powerful, elegant, ensure, facilitate, delve, landscape, load-bearing, utilize, "it's worth noting", "importantly", "in order to", "at its core", "ultimately", "the key insight", "simply", "just".
- Emoji, bold for emphasis in running text, exclamation marks.
