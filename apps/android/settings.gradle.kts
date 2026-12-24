pluginManagement { repositories { google(); mavenCentral(); gradlePluginPortal() } }
dependencyResolutionManagement {
    repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)
    repositories { google(); mavenCentral() }
}
rootProject.name = "WendyAndroid"
include(":app")
for (module in listOf("runtime", "host", "ui", "vpn", "sites")) {
    include(":wendy-$module")
    project(":wendy-$module").projectDir = file("../../sdk/kotlin/$module")
}
include(":wendy-kit")
project(":wendy-kit").projectDir = file("../../sdk/kotlin/camera")
include(":wendy-playback")
project(":wendy-playback").projectDir = file("../../sdk/kotlin/player")
include(":wendy-services")
project(":wendy-services").projectDir = file("../../sdk/kotlin/platform")
