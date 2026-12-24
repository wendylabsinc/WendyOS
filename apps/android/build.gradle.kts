plugins {
    id("com.android.application") version "8.13.2" apply false
    id("org.jetbrains.kotlin.android") version "2.3.20" apply false
    id("org.jetbrains.kotlin.plugin.compose") version "2.3.20" apply false
}

// Keep the same dependency graph when these libraries are consumed as binaries.
subprojects {
    plugins.withId("com.android.library") {
        apply(plugin = "maven-publish")
        group = "dev.wendy"
        version = providers.gradleProperty("wendyVersion").getOrElse("0.1.0-local")
        extensions.configure<com.android.build.api.dsl.LibraryExtension> {
            publishing { singleVariant("release") }
        }
        extensions.configure<PublishingExtension> {
            repositories.maven {
                name = "bundle"
                url = rootProject.layout.buildDirectory.dir("wendy/repository").get().asFile.toURI()
            }
        }
        afterEvaluate {
            extensions.configure<PublishingExtension> {
                publications.create<MavenPublication>("release") {
                    from(components["release"])
                }
            }
        }
    }
}
