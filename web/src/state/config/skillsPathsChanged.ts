/** Compares effective path lists; missing lists mean empty. */
export const skillsPathsChanged = (
  previous: readonly string[] | undefined,
  next: readonly string[] | undefined,
): boolean => {
  const before = previous ?? [];
  const after = next ?? [];
  return before.length !== after.length || before.some((path, index) => path !== after[index]);
};
