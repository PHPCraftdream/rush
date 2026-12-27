/**
 * Rollback switch for the v1 queue client (plan §5.4 compatibility): disabling
 * new v1 admission only — already-accepted items stay server-side and drain.
 */

/** True while the rollback window disables new v1 admissions client-side. */
export const QUEUE_ROLLBACK = false;
