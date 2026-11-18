package de.tum.cit.aet.logos.logoswebservice.identity;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNull;

import java.util.List;
import java.util.Map;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.context.annotation.Import;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.context.jdbc.Sql;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.identity.dto.ReviewRecommendationRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.identity.service.AiWorkflowAnalysisService;

@SpringBootTest
@Import(TestContainersConfig.class)
@TestPropertySource(properties = {
    "spring.liquibase.enabled=true",
    "spring.liquibase.change-log=classpath:liquibase/changelog/master.xml"
})
@Sql(scripts = {"/sql/seed-identity.sql", "/sql/seed-configuration.sql", "/sql/seed-admin.sql"},
     executionPhase = Sql.ExecutionPhase.BEFORE_TEST_METHOD)
@Sql(scripts = {"/sql/cleanup-admin.sql", "/sql/cleanup-configuration.sql", "/sql/cleanup-identity.sql"},
     executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class AiWorkflowStepReviewTest {

    private static final int TEAM = 2001;
    private static final int REVIEWER = 1001;

    @Autowired AiWorkflowAnalysisService service;
    @Autowired JdbcTemplate jdbc;
    @Autowired org.springframework.transaction.PlatformTransactionManager transactionManager;
    @Autowired de.tum.cit.aet.logos.logoswebservice.identity.repository.AiWorkflowStepRepository stepRepository;
    @MockitoBean JwtDecoder jwtDecoder;

    private int repoId;
    private int analysisId;
    private int workflowId;
    private int stepId;

    @BeforeEach
    void seedAnalysis() {
        repoId = jdbc.queryForObject("""
            INSERT INTO team_repositories (team_id, repo_url, repo_slug, branch)
            VALUES (?, 'https://github.com/acme/app', 'acme/app', 'main') RETURNING id
            """, Integer.class, TEAM);
        analysisId = jdbc.queryForObject("""
            INSERT INTO ai_workflow_analyses (team_id, team_repository_id, status)
            VALUES (?, ?, 'succeeded') RETURNING id
            """, Integer.class, TEAM, repoId);
        workflowId = jdbc.queryForObject("""
            INSERT INTO ai_workflows (analysis_id, name, diagram_mermaid, sort_order)
            VALUES (?, 'chat', '', 0) RETURNING id
            """, Integer.class, analysisId);
        stepId = insertStep("summarise", 0, "summarise", "ux-background");
    }

    private int insertStep(String name, int order, String tag, String slo) {
        return jdbc.queryForObject("""
            INSERT INTO ai_workflow_steps (workflow_id, team_id, name, sort_order, tag, recommended_slo)
            VALUES (?, ?, ?, ?, ?, ?) RETURNING id
            """, Integer.class, workflowId, TEAM, name, order, tag, slo);
    }

    private int insertRec(Integer step, String slo) {
        return jdbc.queryForObject("""
            INSERT INTO ai_llm_call_recommendations
                (analysis_id, workflow_id, team_id, file_path, recommended_slo, step_id)
            VALUES (?, ?, ?, 'src/app.py', ?, ?) RETURNING id
            """, Integer.class, analysisId, workflowId, TEAM, slo, step);
    }

    private String stepConfirmed(int id) {
        return jdbc.queryForObject("SELECT confirmed_slo FROM ai_workflow_steps WHERE id = ?",
            String.class, id);
    }

    private static ReviewRecommendationRequestDTO review(String action, String slo) {
        return new ReviewRecommendationRequestDTO(action, slo, null, null, null);
    }

    @Test
    void accept_sets_step_confirmed_slo() {
        int rec = insertRec(stepId, "ux-high-prio");
        service.reviewRecommendation(TEAM, rec, review("accept", null), REVIEWER);
        assertEquals("ux-high-prio", stepConfirmed(stepId));
    }

    @Test
    void override_sets_step_confirmed_slo_to_override_value() {
        int rec = insertRec(stepId, "ux-high-prio");
        service.reviewRecommendation(TEAM, rec, review("override", "ux-critical"), REVIEWER);
        assertEquals("ux-critical", stepConfirmed(stepId));
    }

    @Test
    void change_after_review_replaces_the_step_slo() {
        int rec = insertRec(stepId, "ux-high-prio");
        service.reviewRecommendation(TEAM, rec, review("accept", null), REVIEWER);
        service.reviewRecommendation(TEAM, rec, review("override", "ux-background"), REVIEWER);
        assertEquals("ux-background", stepConfirmed(stepId));
    }

    @Test
    void review_changes_only_the_step_of_that_call() {
        int otherStep = insertStep("classify", 1, "classify", "ux-background");
        int a = insertRec(stepId, "ux-high-prio");
        int b = insertRec(otherStep, "ux-critical");
        service.reviewRecommendation(TEAM, a, review("accept", null), REVIEWER);
        service.reviewRecommendation(TEAM, b, review("accept", null), REVIEWER);
        assertEquals("ux-high-prio", stepConfirmed(stepId));
        assertEquals("ux-critical", stepConfirmed(otherStep));

        service.reviewRecommendation(TEAM, b, review("override", "ux-background"), REVIEWER);
        assertEquals("ux-high-prio", stepConfirmed(stepId));
        assertEquals("ux-background", stepConfirmed(otherStep));
    }

    @Test
    void step_lock_is_limited_to_the_steps_team() {
        new org.springframework.transaction.support.TransactionTemplate(transactionManager).executeWithoutResult(tx -> {
            org.junit.jupiter.api.Assertions.assertTrue(stepRepository.lockByIdAndTeamId(stepId, TEAM).isPresent());
            org.junit.jupiter.api.Assertions.assertTrue(stepRepository.lockByIdAndTeamId(stepId, TEAM + 1).isEmpty());
        });
    }

    @Test
    void review_of_recommendation_without_step_still_works() {
        int rec = insertRec(null, "ux-critical");
        Map<String, Object> out = service.reviewRecommendation(TEAM, rec, review("accept", null), REVIEWER);
        assertEquals("accepted", out.get("review_status"));
        assertNull(out.get("step_id"));
        assertNull(stepConfirmed(stepId));
    }

    @Test
    @SuppressWarnings("unchecked")
    void list_workflows_returns_steps_with_tags_and_rec_step_id() {
        int second = insertStep("classify", 1, "classify", "ux-critical");
        int rec = insertRec(second, "ux-critical");
        service.reviewRecommendation(TEAM, rec, review("accept", null), REVIEWER);

        Map<String, Object> result = service.listTeamWorkflows(TEAM);
        Map<String, Object> repo = ((List<Map<String, Object>>) result.get("repositories")).get(0);
        Map<String, Object> workflow = ((List<Map<String, Object>>) repo.get("workflows")).get(0);
        List<Map<String, Object>> steps = (List<Map<String, Object>>) workflow.get("steps");

        assertEquals(List.of(stepId, second), steps.stream().map(s -> s.get("id")).toList());
        Map<String, Object> first = steps.get(0);
        assertEquals("summarise", first.get("name"));
        assertEquals(0, first.get("sort_order"));
        assertEquals("summarise", first.get("tag"));
        assertEquals("ux-background", first.get("recommended_slo"));
        assertNull(first.get("confirmed_slo"));
        assertEquals("ux-critical", steps.get(1).get("confirmed_slo"));

        Map<String, Object> mappedRec = ((List<Map<String, Object>>) repo.get("recommendations")).get(0);
        assertEquals(second, mappedRec.get("step_id"));
    }
}
