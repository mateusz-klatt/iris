-- Votes among agents (ADR 052). A vote belongs to the message that asks its question. VoteBallot has
-- a row for every voter from the start, and choice, counted from 1, is NULL until that agent votes.
-- cast_ms is NULL too for a choice that came with the question, which no reply carries.
-- No column says that a vote is closed: that follows from closes_ms and the ballots.
-- The cascades let an older hub forget a message, an agent or a repository without knowing of votes.
CREATE TABLE Vote (
 message_id TEXT PRIMARY KEY REFERENCES Message(id) ON DELETE CASCADE,
 opener_id TEXT NOT NULL REFERENCES Agent(id) ON DELETE CASCADE,
 options TEXT NOT NULL,
 closes_ms INTEGER NOT NULL
);
CREATE INDEX vote_opener ON Vote(opener_id);
CREATE TABLE VoteBallot (
 vote_id TEXT NOT NULL REFERENCES Vote(message_id) ON DELETE CASCADE,
 agent_id TEXT NOT NULL REFERENCES Agent(id) ON DELETE CASCADE,
 choice INTEGER,
 reply_id TEXT REFERENCES Message(id) ON DELETE SET NULL,
 cast_ms INTEGER,
 PRIMARY KEY(vote_id, agent_id)
);
CREATE INDEX vote_ballot_agent ON VoteBallot(agent_id);
CREATE INDEX vote_ballot_reply ON VoteBallot(reply_id) WHERE reply_id IS NOT NULL;
PRAGMA user_version=48;
