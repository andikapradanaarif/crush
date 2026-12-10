# notebook_recall

Search and retrieve full details from previous events that were compacted
into the notebook. Each entry covers one specific event (file read, file
edit, command, decision).

Usage:
notebook_recall("file:auth.go") — retrieve all events that touched auth.go
notebook_recall("turn:5") — retrieve all events from turn 5
notebook_recall("segment:5.2") — retrieve all events from segment 2 of turn 5
notebook_recall("command") — retrieve all command events
notebook_recall("decision") — retrieve all decision events
notebook_recall("checkpoint") — retrieve consolidated checkpoints (established facts + open questions)
notebook_recall("auth.go") — fuzzy text search for auth.go
notebook_recall("cross:auth.go") — search across sessions in this project via mem0 (requires sync enabled; the memory server must accept metadata filters or return JSON memories, otherwise cross: returns nothing rather than leaking other projects)
notebook_recall("result:<tool_call_id>") — retrieve the original full output of a tool call that was compacted to a stub or digested

Returns: full notebook entries with all preserved details, or the
original tool result for result: queries.
Each entry is about ONE event — no noise from unrelated events.

Entries describe past events, and `result:` returns recorded tool
output — neither has the file's current bytes. Re-read the file for the
bytes you'll modify.
