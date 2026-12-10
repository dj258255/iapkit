package io.github.dj258255.iapkit;

import java.lang.annotation.ElementType;
import java.lang.annotation.Retention;
import java.lang.annotation.RetentionPolicy;
import java.lang.annotation.Target;
import org.junit.jupiter.api.extension.ConditionEvaluationResult;
import org.junit.jupiter.api.extension.ExecutionCondition;
import org.junit.jupiter.api.extension.ExtendWith;
import org.junit.jupiter.api.extension.ExtensionContext;

/** 시험 DB가 없으면 클래스를 건너뛴다 */
@Retention(RetentionPolicy.RUNTIME)
@Target(ElementType.TYPE)
@ExtendWith(RequiresDb.Cond.class)
@interface RequiresDb {
    class Cond implements ExecutionCondition {
        @Override
        public ConditionEvaluationResult evaluateExecutionCondition(ExtensionContext ctx) {
            return TestDb.available() ? ConditionEvaluationResult.enabled("db ok") : ConditionEvaluationResult.disabled("no test database (set TEST_DATABASE_URL or start Docker)");
        }
    }
}
