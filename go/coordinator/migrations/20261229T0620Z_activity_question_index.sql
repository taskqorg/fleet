-- Who asked and who answered a question is read by the question itself: one without a task is in no other index.
CREATE INDEX activity_question ON activity (subject, seq DESC) WHERE kind = 'question';
