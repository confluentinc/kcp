# Sourced by run.sh: picks one CI shard's share of the suite's tests.
#
# Every test converts and rolls the same gateway route in one cluster, so the
# tests cannot run in parallel inside one environment. CI runs the suite as
# SHARD_COUNT jobs instead, each with its own cluster, and each job runs only
# its own share of the tests.
#
# The share is derived from the test binary's own list, not hand-written per
# shard, so a test added later always lands in exactly one shard: the names are
# sorted and shard SHARD_INDEX (1-based) keeps every SHARD_COUNT-th name from
# position SHARD_INDEX. The unit tests in the package are shared out too.
#
# Unit-tested by shard_test.go (make test-go; not built into the e2e binary).

# shard_validate INDEX COUNT: succeeds when both are empty (no sharding) or
# when INDEX is in 1..COUNT; otherwise prints why and fails.
shard_validate() {
  local index="$1" count="$2"
  if [ -z "${index}" ] && [ -z "${count}" ]; then
    return 0
  fi
  if [ -z "${index}" ] || [ -z "${count}" ]; then
    echo "FATAL: set both SHARD_INDEX and SHARD_COUNT, or neither (got SHARD_INDEX='${index}', SHARD_COUNT='${count}')" >&2
    return 1
  fi
  case "${index}${count}" in
    *[!0-9]*)
      echo "FATAL: SHARD_INDEX and SHARD_COUNT must be whole numbers (got SHARD_INDEX='${index}', SHARD_COUNT='${count}')" >&2
      return 1
      ;;
  esac
  if [ "${count}" -lt 1 ] || [ "${index}" -lt 1 ] || [ "${index}" -gt "${count}" ]; then
    echo "FATAL: SHARD_INDEX must be between 1 and SHARD_COUNT (got SHARD_INDEX=${index}, SHARD_COUNT=${count})" >&2
    return 1
  fi
}

# shard_pick INDEX COUNT: reads test names (the output of -test.list) on stdin
# and prints this shard's names, one per line. Fails when the list holds no
# tests, or when this shard would get none.
shard_pick() {
  local index="$1" count="$2" names picked
  names="$(grep -E '^Test[A-Za-z0-9_]*$' | LC_ALL=C sort -u)" || true
  if [ -z "${names}" ]; then
    echo "FATAL: the test binary listed no tests to shard" >&2
    return 1
  fi
  picked="$(printf '%s\n' "${names}" | awk -v i="${index}" -v n="${count}" '(NR - 1) % n == i - 1')"
  if [ -z "${picked}" ]; then
    echo "FATAL: shard ${index} of ${count} got no tests (only $(printf '%s\n' "${names}" | wc -l | tr -d ' ') listed)" >&2
    return 1
  fi
  printf '%s\n' "${picked}"
}

# shard_regex: reads test names on stdin and prints a -test.run pattern that
# matches exactly those top-level tests, e.g. ^(TestA|TestB)$.
shard_regex() {
  printf '^(%s)$\n' "$(paste -sd '|' -)"
}
