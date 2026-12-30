pluginManagement { repositories { google(); mavenCentral(); gradlePluginPortal() } }
val sdk = providers.environmentVariable("WENDY_ANDROID_SDK").orNull?.let { file(it) }
    ?: error("Set WENDY_ANDROID_SDK to the unpacked Android SDK.")
check(sdk.resolve("repository/dev/wendy").isDirectory) { "Missing Wendy repository at $sdk" }
dependencyResolutionManagement {
    repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)
    repositories {
        exclusiveContent {
            forRepository { maven { url = sdk.resolve("repository").toURI() } }
            filter { includeGroup("dev.wendy") }
        }
        google()
        mavenCentral()
    }
}
rootProject.name = "Connections"
