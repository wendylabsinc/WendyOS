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
include(":camera")
project(":camera").projectDir = file("../../sdk/kotlin/camera")
include(":camera-player")
project(":camera-player").projectDir = file("../../sdk/kotlin/player")
include(":camera-platform")
project(":camera-platform").projectDir = file("../../sdk/kotlin/platform")
