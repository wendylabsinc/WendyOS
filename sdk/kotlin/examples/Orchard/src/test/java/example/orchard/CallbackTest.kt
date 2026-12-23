package example.orchard

import org.junit.Assert.*
import org.junit.Test

class CallbackTest {
    private val base = "https://orchard.example.invalid/auth/callback"
    private val reply = "state=abc&code=test&iss=https%3A%2F%2Fauth.example.invalid%2Frealms%2Ftest"

    @Test fun exactDestinationAndSingleMatchingState() {
        assertTrue(validCallback(base, "abc", "$base?$reply"))
        for (url in listOf(
            "$base?${reply.replace("abc", "old")}",
            "$base?${reply.substringAfter('&')}",
            "$base?$reply&%73tate=abc",
            "$base?$reply#fragment",
            "$base/?$reply",
            "$base?${reply.replace("abc", "%xx")}",
            "https://orchard.example.invalid.evil.invalid/auth/callback?$reply",
            "https://user@orchard.example.invalid/auth/callback?$reply",
            "http://orchard.example.invalid/auth/callback?$reply",
        )) assertFalse(validCallback(base, "abc", url))
    }

    @Test fun rejectIncompleteOrAmbiguousLinksBeforeConsumingTheLogin() {
        for (query in listOf(
            "state=abc",
            "state=abc&code=test",
            "state=abc&iss=issuer",
            "state=abc&code=&iss=issuer",
            "$reply&%63ode=other",
            "$reply&i%73s=other",
            "$reply&error=access_denied",
            "state=abc&error=&error=access_denied",
        )) assertFalse(validCallback(base, "abc", "$base?$query"))
        assertTrue(validCallback(base, "abc", "$base?state=abc&error=access_denied"))
        assertTrue(validCallback(base, "abc", "$base?$reply"))
    }

    @Test fun noPendingLoginAfterRestart() {
        assertFalse(validCallback(base, null, "$base?$reply"))
        assertFalse(validCallback(base, "abc", null))
        assertNull(loginState("https://auth.example.invalid/authorize"))
    }
}
