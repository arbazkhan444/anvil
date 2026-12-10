-- 0034_conversation_task.sql — bind an intake conversation to the task it specs.
--
-- The intake chat writes the approved spec for one code task. The link is
-- nullable: ordinary conversations and the shared chat stay unbound, and
-- deleting the task detaches (does not delete) the conversation history.

ALTER TABLE conversations ADD COLUMN IF NOT EXISTS task_id BIGINT
  REFERENCES tasks(id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS conversations_task_id ON conversations (task_id) WHERE task_id IS NOT NULL;
