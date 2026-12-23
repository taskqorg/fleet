-- What a reviewer said of each finding of the earlier reviews: "F1 closed", "F1 not fixed" or "F1 new case".
ALTER TABLE review_result_work ADD COLUMN earlier_findings text[];
