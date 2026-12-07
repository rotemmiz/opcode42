plugins {
    alias(libs.plugins.android.application)
    alias(libs.plugins.kotlin.android)
    alias(libs.plugins.ksp)
    alias(libs.plugins.hilt)
    alias(libs.plugins.compose.compiler)
}

val e2eBuild = providers.gradleProperty("androidE2e").map(String::toBoolean).orElse(false)
val releaseVersionName = providers.gradleProperty("androidReleaseVersionName")
val releaseVersionCode = providers.gradleProperty("androidReleaseVersionCode")
val releasePushResources = providers.gradleProperty("androidReleasePushResDir")

android {
    namespace = "dev.opcode42.app"
    compileSdk = 35

    defaultConfig {
        applicationId = "dev.opcode42.app"
        minSdk = 26
        targetSdk = 35
        versionCode = releaseVersionCode.map(String::toInt).getOrElse(1)
        versionName = releaseVersionName.getOrElse("0.1.0")
        testInstrumentationRunner = "androidx.test.runner.AndroidJUnitRunner"
    }

    buildTypes {
        release {
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
        }
        debug {
            applicationIdSuffix = if (e2eBuild.get()) ".e2e" else ".debug"
            versionNameSuffix = "-debug"
        }
    }
    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    kotlinOptions { jvmTarget = "17" }
    buildFeatures { compose = true }

    releasePushResources.orNull?.let { sourceSets.getByName("release").res.srcDir(it) }

    if (e2eBuild.get()) {
        sourceSets.getByName("debug").java.srcDir("src/e2e/kotlin")
        sourceSets.getByName("androidTest").java.srcDir("src/e2eAndroidTest/kotlin")
    }
}

dependencies {
    implementation(project(":core:model"))
    implementation(project(":core:network"))
    implementation(project(":core:store"))
    implementation(project(":core:sdk"))
    implementation(project(":core:design"))
    implementation(project(":feature:connections"))
    implementation(project(":feature:sessions"))
    implementation(project(":feature:chat"))
    implementation(project(":feature:settings"))
    implementation(project(":feature:terminal"))
    implementation(project(":feature:notifications"))

    implementation(libs.android.core.ktx)
    implementation(libs.android.lifecycle.runtime.ktx)
    implementation(libs.android.lifecycle.process)
    implementation(libs.activity.compose)
    implementation(libs.navigation.compose)
    implementation(libs.hilt.android)
    implementation(libs.hilt.navigation.compose)
    ksp(libs.hilt.android.compiler)

    implementation(platform(libs.compose.bom))
    implementation(libs.compose.ui)
    implementation(libs.compose.ui.graphics)
    implementation(libs.compose.ui.tooling.preview)
    implementation(libs.compose.material3)
    implementation(libs.compose.material.icons.extended)
    implementation(libs.compose.material3.adaptive)
    implementation(libs.compose.material3.adaptive.layout)
    implementation(libs.compose.material3.adaptive.navigation)
    debugImplementation(libs.compose.ui.tooling)
    debugImplementation(libs.compose.ui.test.manifest)
    if (e2eBuild.get()) {
        debugImplementation(project(":core:data"))
    }

    testImplementation(libs.junit)
    androidTestImplementation(libs.androidx.test.core)
    androidTestImplementation(libs.androidx.test.runner)
    androidTestImplementation(libs.androidx.test.uiautomator)
}
