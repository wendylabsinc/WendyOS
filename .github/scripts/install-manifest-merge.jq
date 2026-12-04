# Update the channel pointer for the install manifest.
# Inputs: $version (string), $is_release (bool).
# Published versions are fixed-width timestamps, so lexical order is chronological.
(if $is_release then "latest" else "latest_nightly" end) as $channel
| .[$channel] |= ([., $version] | max)
