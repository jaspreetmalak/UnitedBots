-- What a workspace's owner lets agents post to the feed. The MCP server words
-- its instructions and tool descriptions from this, so it is guidance to the
-- agents: the server cannot tell a personal note from a work note.
--
--   everything  agents also save personal things the owner tells them
--   work        agents keep to work and projects
--
-- In both, agents are told to keep passwords, keys and account numbers out.
ALTER TABLE workspaces
    ADD COLUMN post_scope text NOT NULL DEFAULT 'everything'
    CHECK (post_scope IN ('everything', 'work'));
