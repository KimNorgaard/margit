---
name: adr
description: Write or review an architecture decision record in docs/adr/ when requested or when a change requires a decision under CONTRIBUTING.md.
---

# Writing an ADR

An ADR is read by technical people who were not part of the discussion.
They should understand it in one read, without looking anything up.

## Steps

1. Apply [When an ADR is required](../../../CONTRIBUTING.md#when-an-adr-is-required).
   Identify the decision and check whether an accepted ADR already covers it.
   If no new decision is needed, explain why and record local choices in the implementation pull request.
   Skip the remaining steps.
1. For feature work, check that each affected feature is listed in `docs/features.md`.
   If one is missing, stop and ask.
   Link all relevant issues when a decision spans features.
   For a fix or audit finding outside the feature list, write `Feature: none` and cite the finding or issue.
   Follow the [project workflow](../../../CONTRIBUTING.md#from-issue-to-implementation) for feature issues only.
1. Read `docs/principles.md`, `docs/concepts/architecture.md`, `docs/concepts/storage.md`, `docs/planned-design.md`, `docs/prior-art.md` and the existing ADRs.
1. Check the subsystem the ADR covers against [Adding lessons](../../../docs/prior-art.md#adding-lessons) in `docs/prior-art.md`.
   If the subsystem has a row in its table, or the file has no lessons for it, stop and ask the human whether to collect lessons first.
   New lessons go in their own pull request, before the ADR's.
1. Copy `docs/adr/0000-template.md` to `docs/adr/NNNN-short-title.md`, using the next free number.
1. Set the status to `proposed` and the date to today.
1. Fill in the sections.
   Then check the text against the rules below and cut everything that fails.
1. Stop.
   The ADR goes in its own pull request.
   Don't write code until it is accepted.

To change an accepted ADR, write a new one that supersedes it.
Then set the old one's status to `superseded by NNNN` and leave the rest untouched.

## Length

- Aim for one screen.
  Two is the limit.
- Context: three to five sentences.
- Decision: what will be built, with names of packages, types, formats and endpoints.
  Use a table or a list when there are more than two of something.
- Alternatives: one bullet per option, with the reason it lost in one or two sentences.
- Consequences: short bullets.
  Always say whether a format or contract changes, whether the change is breaking, and how it is tested.
- Link to `docs/concepts/` or `principles.md` instead of repeating them.

## Language

- Short sentences.
  Subject, verb, object.
- Use common words and the standard technical term.
  Write "use", not "leverage".
- Say what the system does, in the present tense for the decision.
- One sentence per line (semantic line breaks).
  Continuation lines in a list are indented to the item's text.
- State facts.
  Don't argue, persuade or praise the design.
- Mark anything unverified as unverified.

Never use:

- Filler and signposting: "it's worth noting", "importantly", "in order to", "the key insight", "at its core", "ultimately".
- Inflated words: "robust", "seamless", "leverage", "crucial", "comprehensive", "powerful", "elegant", "ensure", "facilitate", "delve", "landscape", "load-bearing".
- Metaphors and analogies.
- "Not X, but Y" constructions used for rhythm.
- Colons that join two clauses.
  Use two sentences.
- Semicolons and em dashes.
- Rhetorical questions.
- Summaries at the end of a section.

## Check before finishing

- Could a new contributor explain the decision after one read?
- Does every sentence say something the reader needs?
  Delete the ones that don't.
- Is there a sentence that needs a second read?
  Split it.
- Are all names (packages, files, flags) real or clearly marked as new?

## Example

Too long:

> In order to ensure a robust separation of concerns, it is crucial that we leverage a layered architecture.
> This approach seamlessly facilitates testability while also providing a clear mental model for contributors.

Plain:

> Imports only go down the layers: `cmd`, transport, use cases, internal packages, `pkg`.
> depguard enforces this.
