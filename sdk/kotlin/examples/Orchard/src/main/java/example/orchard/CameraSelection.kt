package example.orchard

import dev.wendy.kit.Camera

/** A missing choice stays selected, including across empty inventories. */
internal fun List<Camera>.selectionID(previous: String?): String? = previous ?: firstOrNull()?.id
