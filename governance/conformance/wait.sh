# The designated first branch proceeds. Everyone else waits for its
# downstream task, not for a signal sent before the store has returned.
if [ "$1" = "$2" ]; then exit 0; fi
remaining=20
while [ ! -s "$1.out" ]; do
    if [ "$remaining" -eq 0 ]; then
        echo "Timed out waiting for $1.out" >&2
        exit 1
    fi
    sleep 1
    remaining=$((remaining - 1))
done
