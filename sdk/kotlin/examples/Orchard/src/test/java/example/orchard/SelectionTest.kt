package example.orchard

import dev.wendy.camera.Camera
import org.junit.Assert.*
import org.junit.Test

class SelectionTest {
    @Test fun refreshingCannotChangeTheFeed() {
        val a = Camera("a", "USB Camera")
        val b = Camera("b", "USB Camera")
        var selection = emptyList<Camera>().selectionID(null)
        assertNull(selection)
        selection = listOf(b, a).selectionID(selection)
        assertEquals("b", listOf(a, b).selectionID(selection))
        for (inventory in listOf(emptyList(), listOf(a), listOf(b, b), listOf(a))) {
            selection = inventory.selectionID(selection)
            assertEquals("b", selection)
            assertNull(inventory.singleOrNull { it.id == selection })
        }
        assertEquals(b, listOf(a, b).single { it.id == selection })
        assertEquals("a", listOf(b).selectionID(a.id))
    }
}
