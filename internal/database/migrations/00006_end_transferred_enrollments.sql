-- +goose Up
-- A transfer used to mark enrollments 'Incomplete: Transferred' without an end
-- date (EN-300), so attendance and the active counts kept treating them as
-- running. This gives those rows the date the resident left.
--
-- The date is core's record of the transfer: the first facility_transfer in
-- public.user_account_history, after the enrollment was created, that moved
-- the resident to a facility other than the class's. The old transfer didn't
-- touch updated_at, so updated_at is the last change before the transfer;
-- it is used only for a row with no transfer record, where it is the best
-- date there is.
UPDATE programs.program_class_enrollments AS pce
SET enrollment_ended_at = COALESCE(
    (SELECT MIN(uah.created_at)
     FROM public.user_account_history AS uah
     JOIN programs.program_class_cohorts AS pc ON pc.id = pce.cohort_id
     WHERE uah.user_id = pce.user_id
       AND uah.action = 'facility_transfer'
       AND uah.facility_id IS DISTINCT FROM pc.facility_id
       AND uah.created_at >= pce.created_at),
    pce.updated_at)
WHERE pce.enrollment_status = 'Incomplete: Transferred'
  AND pce.enrollment_ended_at IS NULL
  AND pce.deleted_at IS NULL;

-- +goose Down
-- Nothing to undo: the rows it changed can't be told apart from transfers
-- that set their own end date.
