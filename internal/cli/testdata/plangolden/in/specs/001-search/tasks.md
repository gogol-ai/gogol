# Tasks: Search

**Input**: Design documents from `/specs/001-search/`
**Prerequisites**: plan.md (required), spec.md (required for user stories), research.md, contracts/

## Format: `[ID] [P?] [Story] Description`

- **[P]**: Can run in parallel (different files, no dependencies)
- **[Story]**: Which user story this task belongs to (e.g., US1, US2)

## Phase 1: Setup (Shared Infrastructure)

**Purpose**: Project initialization and basic structure

- [X] T001 Create the package layout in `search/`
- [X] T002 [P] Configure the linter

---

## Phase 2: Foundational (Blocking Prerequisites)

**Purpose**: Core infrastructure that MUST be complete before ANY user story

- [ ] T003 Add the index type in `search/index.go`
- [x] T004 [P] Add the tokenizer in `search/token.go`

**Checkpoint**: Foundation ready

---

## Phase 3: User Story 1 - Search by word (Priority: P1) 🎯 MVP

**Goal**: A user finds documents by a word

### Tests for User Story 1 (OPTIONAL - only if tests requested) ⚠️

- [ ] T005 [P] [US1] Contract test for the query in `search/query_test.go`

### Implementation for User Story 1

- [ ] T006 [US1] Implement `Query` in `search/query.go` (depends on T003)
  with the ranking the plan describes
- [ ] T007 [US1] Wire the command in `cmd/search/main.go`

**Checkpoint**: User Story 1 is functional

---

## Phase 4: Polish & Cross-Cutting Concerns

- [ ] T008 [P] Documentation updates in `docs/`

---

## Dependencies & Execution Order

### Phase Dependencies

- **Setup (Phase 1)**: No dependencies
- **Foundational (Phase 2)**: Depends on Setup completion - BLOCKS all user stories

## Parallel Example: User Story 1

```bash
# Launch the tests for User Story 1 together:
Task: "Contract test for the query in search/query_test.go"
- [ ] T999 not a task
## Phase 9: not a phase
```

## Notes

- [P] tasks = different files, no dependencies
