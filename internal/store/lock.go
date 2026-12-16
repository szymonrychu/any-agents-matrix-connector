package store

// WorkerLockID is the key of the advisory lock that the working process holds, and that the
// configuration move takes so that no working process writes the configuration tables meanwhile.
const WorkerLockID int64 = 0x6b6d63_0001 // "kmc", 1
