package de.tum.cit.aet.logos.logoswebservice.identity.service;

import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertTrue;

import org.junit.jupiter.api.Test;

class AiWorkflowAnalysisServicePromptTest {

    @Test
    void manualQueueTemplateIncludesObjectivePriorityContract() {
        String task = AiWorkflowAnalysisService.ANALYSIS_TASK_TEMPLATE;
        assertTrue(task.contains("\"objective_priority\""),
            "manual queue template must request objective_priority");
        assertTrue(task.contains("full ranking of latency, quality, and price"),
            "manual queue template must document ranking semantics");
        assertTrue(task.contains("ux-critical"),
            "manual queue template must document SLO-derived defaults");
        String formatted = task.formatted("acme/app", "https://github.com/acme/app", "src");
        assertTrue(formatted.contains("objective_priority"));
        assertTrue(formatted.contains("Repository: acme/app"));
    }

    @Test
    void templateAsksForAStableStepNamePerCall() {
        String task = AiWorkflowAnalysisService.ANALYSIS_TASK_TEMPLATE;
        assertTrue(task.contains("\"step\""), "schema must carry a step field");
        assertTrue(task.contains("its own"),
            "prompt must ask for a name per call");
        assertTrue(task.contains("distinct, short, human-readable step name"),
            "prompt must ask for a distinct human-readable step name");
        assertTrue(task.contains("keep the same call's name the same every time"),
            "prompt must require the name to be stable across analyses");
        assertFalse(task.contains("share its name"),
            "calls must not share a step name");
    }
}
