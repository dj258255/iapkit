plugins {
    java
    id("org.springframework.boot") version "3.5.16"
}

java {
    toolchain { languageVersion = JavaLanguageVersion.of(21) }
}

repositories { mavenCentral() }

dependencies {
    implementation(platform("org.springframework.boot:spring-boot-dependencies:3.5.16"))
    // 같은 저장소의 키트를 그대로 쓴다. 자기 앱에서는 배포된 좌표(io.github.dj258255:iapkit-spring-boot-starter:버전)를 넣는다
    implementation(project(":"))
    runtimeOnly("org.postgresql:postgresql")

    testImplementation("org.springframework.boot:spring-boot-starter-test")
    testRuntimeOnly("org.junit.platform:junit-platform-launcher")
}

tasks.test {
    useJUnitPlatform()
    // 시험 DB는 환경 변수 TEST_DATABASE_URL(postgres://user@host:port/db?sslmode=disable). 없으면 시험을 건너뛴다
    environment("TEST_DATABASE_URL", System.getenv("TEST_DATABASE_URL") ?: "")
    testLogging {
        events("passed", "failed", "skipped")
        exceptionFormat = org.gradle.api.tasks.testing.logging.TestExceptionFormat.FULL
    }
}
