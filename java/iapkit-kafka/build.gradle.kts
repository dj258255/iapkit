// 권한 변경 이벤트를 Kafka 토픽으로 내는 출구(docs/msa.md 4.3, Go판 kafka/). Kafka 의존성은 이 모듈에만 있다
plugins {
    `java-library`
    `maven-publish`
}

group = rootProject.group
version = rootProject.version

java {
    toolchain { languageVersion = JavaLanguageVersion.of(21) }
    withSourcesJar()
}

repositories { mavenCentral() }

dependencies {
    api(project(":"))
    // 버전은 키트의 Spring Boot BOM을 따른다. 설정 값(ProducerConfig)을 앱이 넘기므로 api
    api("org.apache.kafka:kafka-clients")

    testImplementation("org.springframework.boot:spring-boot-starter-test")
    testRuntimeOnly("org.junit.platform:junit-platform-launcher")
}

tasks.test {
    useJUnitPlatform()
    // 브로커 시험은 TEST_KAFKA_BROKERS와 TEST_DATABASE_URL이 둘 다 있을 때만 돈다
    environment("TEST_DATABASE_URL", System.getenv("TEST_DATABASE_URL") ?: "")
    environment("TEST_KAFKA_BROKERS", System.getenv("TEST_KAFKA_BROKERS") ?: "")
    testLogging {
        events("passed", "failed", "skipped")
        showStandardStreams = false
        exceptionFormat = org.gradle.api.tasks.testing.logging.TestExceptionFormat.FULL
    }
}

publishing {
    publications {
        create<MavenPublication>("maven") { from(components["java"]) }
    }
}
