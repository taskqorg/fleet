-- A live check that could not run is not an attempt, so the check after its repair can be the third admission.
ALTER TABLE task_delivery_verification DROP CONSTRAINT task_delivery_verification_attempt_check,
  ADD CONSTRAINT task_delivery_verification_attempt_check CHECK (attempt > 0);
