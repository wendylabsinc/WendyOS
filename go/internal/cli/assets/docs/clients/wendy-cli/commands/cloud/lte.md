# LTE status and recovery

Run `wendy cloud device lte status <device-uuid>` to see the last reported LTE setup state and modem inventory.

If `revokedReaderKeyIds` appears, update the reader list to include only approved sessions. The modem can keep working while publication of a new recovery password waits for this change.

Run `wendy cloud device lte recover <device-uuid>` to write the last saved modem password to standard output from a session approved to read it.
