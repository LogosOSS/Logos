package de.tum.cit.aet.logos.logoswebservice.identity.entity;

import jakarta.persistence.Column;
import jakarta.persistence.Entity;
import jakarta.persistence.GeneratedValue;
import jakarta.persistence.GenerationType;
import jakarta.persistence.Id;
import jakarta.persistence.Table;

/** One named step of a workflow; it carries the SLO the owner confirmed for it and an optional request tag. */
@Entity
@Table(name = "ai_workflow_steps")
public class AiWorkflowStep {

    @Id
    @GeneratedValue(strategy = GenerationType.IDENTITY)
    private Integer id;

    @Column(nullable = false)
    private Integer workflowId;

    @Column(nullable = false)
    private Integer teamId;

    @Column(nullable = false)
    private String name;

    @Column(nullable = false)
    private Integer sortOrder = 0;

    private String tag;

    // Mermaid node id of the step in the diagram of its workflow; null when the analysis named none.
    private String nodeId;

    @Column(nullable = false)
    private String recommendedSlo;

    private String confirmedSlo;

    public Integer getId() { return id; }
    public Integer getWorkflowId() { return workflowId; }
    public Integer getTeamId() { return teamId; }
    public String getName() { return name; }
    public Integer getSortOrder() { return sortOrder; }
    public String getTag() { return tag; }
    public String getNodeId() { return nodeId; }
    public String getRecommendedSlo() { return recommendedSlo; }
    public String getConfirmedSlo() { return confirmedSlo; }

    public void setWorkflowId(Integer workflowId) { this.workflowId = workflowId; }
    public void setTeamId(Integer teamId) { this.teamId = teamId; }
    public void setName(String name) { this.name = name; }
    public void setSortOrder(Integer sortOrder) { this.sortOrder = sortOrder; }
    public void setTag(String tag) { this.tag = tag; }
    public void setNodeId(String nodeId) { this.nodeId = nodeId; }
    public void setRecommendedSlo(String recommendedSlo) { this.recommendedSlo = recommendedSlo; }
    public void setConfirmedSlo(String confirmedSlo) { this.confirmedSlo = confirmedSlo; }
}
