package de.tum.cit.aet.logos.logoswebservice.operations.service;

import java.sql.Timestamp;
import java.time.ZoneOffset;
import java.time.ZonedDateTime;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Isolation;
import org.springframework.transaction.annotation.Transactional;

import de.tum.cit.aet.logos.logoswebservice.operations.repository.RequestLatencyProjection;
import de.tum.cit.aet.logos.logoswebservice.operations.repository.LogEntryRepository;
import de.tum.cit.aet.logos.logoswebservice.operations.repository.ModelBreakdownProjection;
import de.tum.cit.aet.logos.logoswebservice.operations.repository.ModelTimeSeriesProjection;
import de.tum.cit.aet.logos.logoswebservice.operations.repository.RequestLogTotalsProjection;
import de.tum.cit.aet.logos.logoswebservice.operations.repository.ProviderOptionProjection;
import de.tum.cit.aet.logos.logoswebservice.operations.repository.ScopeOptionProjection;
import de.tum.cit.aet.logos.logoswebservice.operations.repository.StatusCountProjection;
import de.tum.cit.aet.logos.logoswebservice.operations.repository.TimeSeriesProjection;

@Service
@Transactional(readOnly = true, isolation = Isolation.REPEATABLE_READ)
public class RequestLogStatsService {

    private static final int[] NICE_BUCKETS = {60, 300, 900, 1800, 3600, 10800, 21600, 43200, 86400};

    /** Below this the hourly rollup has nothing to offer; see {@code useRollup}. */
    private static final int SECONDS_PER_HOUR = 3600;

    private final LogEntryRepository logEntryRepository;

    public RequestLogStatsService(LogEntryRepository logEntryRepository) {
        this.logEntryRepository = logEntryRepository;
    }

    /**
     * Aggregates for one time range, optionally narrowed to a team, a single
     * requester, a provider or provider type, an API key, and/or failed requests
     * only.
     *
     * {@code userId} / {@code teamId} / {@code providerId} / {@code providerType}
     * are nullable and independent: null means "everyone" / "every provider" /
     * "every provider type", and they combine (a user within a team on one
     * provider). {@code errorsOnly} keeps only rows whose outcome is {@code
     * error} or {@code timeout}. The scope reaches every aggregate below,
     * because they are all drawn on the same page — a filter that moved only
     * some of them would leave the page contradicting itself.
     */
    public Map<String, Object> getRequestLogStats(String startDate, String endDate, int targetBuckets,
                                                  Integer userId, Integer teamId) {
        return getRequestLogStats(startDate, endDate, targetBuckets, userId, teamId, null, false);
    }

    public Map<String, Object> getRequestLogStats(String startDate, String endDate, int targetBuckets,
                                                  Integer userId, Integer teamId,
                                                  Integer providerId, boolean errorsOnly) {
        return getRequestLogStats(startDate, endDate, targetBuckets, userId, teamId, providerId, errorsOnly, List.of());
    }

    /**
     * Same as above, additionally narrowed to {@code modelIds}; empty means every model.
     */
    public Map<String, Object> getRequestLogStats(String startDate, String endDate, int targetBuckets,
                                                  Integer userId, Integer teamId,
                                                  Integer providerId, boolean errorsOnly,
                                                  List<Integer> modelIds) {
        return getRequestLogStats(startDate, endDate, targetBuckets, userId, teamId, providerId, null,
            errorsOnly, modelIds);
    }

    /**
     * Same as above, additionally narrowed to one API key; {@code apiKeyId}
     * null means every key.
     */
    public Map<String, Object> getRequestLogStats(String startDate, String endDate, int targetBuckets,
                                                  Integer userId, Integer teamId,
                                                  Integer providerId, Integer apiKeyId, boolean errorsOnly,
                                                  List<Integer> modelIds) {
        return getRequestLogStats(startDate, endDate, targetBuckets, userId, teamId, providerId, null, apiKeyId,
            errorsOnly, modelIds, null, List.of());
    }

    public Map<String, Object> getRequestLogStats(String startDate, String endDate, int targetBuckets,
            Integer userId, Integer teamId, Integer providerId, String providerType, Integer apiKeyId,
            boolean errorsOnly, List<Integer> modelIds, String status, List<Integer> providerIds) {
        ZonedDateTime now = ZonedDateTime.now(ZoneOffset.UTC);
        ZonedDateTime endDt = endDate != null ? ZonedDateTime.parse(endDate).withZoneSameInstant(ZoneOffset.UTC) : now;
        ZonedDateTime startDt = startDate != null
                ? ZonedDateTime.parse(startDate).withZoneSameInstant(ZoneOffset.UTC)
                : endDt.minusDays(30);

        if (startDt.isAfter(endDt)) {
            throw new IllegalArgumentException("start_date must be before end_date");
        }

        long durationSeconds = Math.max(endDt.toEpochSecond() - startDt.toEpochSecond(), 1);
        int bucketSeconds = chooseBucketSeconds(durationSeconds, Math.max(targetBuckets, 1));

        Timestamp startTs = Timestamp.from(startDt.toInstant());
        Timestamp endTs   = Timestamp.from(endDt.toInstant());

        // The hourly rollup cannot express a bucket shorter than an hour. Those
        // ranges are short enough that idx_log_entry_effective_ts serves them
        // from log_entry directly, which is what useRollup = false selects.
        boolean useRollup = bucketSeconds >= SECONDS_PER_HOUR;

        Map<String, Object> totals = queryTotals(startTs, endTs, userId, teamId, providerId, providerType, apiKeyId, errorsOnly, modelIds, status, providerIds);
        Map<String, Integer> statusCounts = queryStatusCounts(startTs, endTs, userId, teamId, providerId, providerType, apiKeyId, errorsOnly, modelIds, status, providerIds);
        List<Map<String, Object>> modelBreakdown = queryModelBreakdown(startTs, endTs, userId, teamId, providerId, providerType, apiKeyId, errorsOnly, modelIds, status, providerIds);
        List<Map<String, Object>> timeSeries = queryTimeSeries(startTs, endTs, bucketSeconds, useRollup, userId, teamId, providerId, providerType, apiKeyId, errorsOnly, modelIds, status, providerIds);
        List<Map<String, Object>> modelTimeSeries = queryModelTimeSeries(startTs, endTs, bucketSeconds, useRollup, userId, teamId, providerId, providerType, apiKeyId, errorsOnly, modelIds, status, providerIds);

        Map<String, Object> stats = new LinkedHashMap<>();
        stats.put("totals", totals);
        stats.put("statusCounts", statusCounts);
        stats.put("modelBreakdown", modelBreakdown);
        stats.put("timeSeries", timeSeries);
        stats.put("modelTimeSeries", modelTimeSeries);

        Map<String, Object> range = new LinkedHashMap<>();
        range.put("start", startDt.toInstant().toString());
        range.put("end", endDt.toInstant().toString());

        Map<String, Object> payload = new LinkedHashMap<>();
        payload.put("range", range);
        payload.put("bucketSeconds", bucketSeconds);
        payload.put("stats", stats);
        return payload;
    }

    /**
     * Delay percentiles of finished requests in a range, per model, provider
     * and reasoning effort, under the same scope as {@link #getRequestLogStats}.
     * Local workers and cloud providers are both covered; {@code local} on a
     * row tells them apart.
     *
     * <p>The queue figure is the time a request spent inside Logos before the
     * provider was called (key lookup, rate limit, budget check, waiting for a
     * database connection); the upstream figure is the provider's own time;
     * the time to first token runs from arrival. A default range is the last
     * 24 hours: percentiles read single rows, so the default stays short.
     */
    public Map<String, Object> getRequestLatencyStats(String startDate, String endDate,
                                                      Integer userId, Integer teamId, Integer providerId,
                                                      Integer apiKeyId, boolean errorsOnly,
                                                      List<Integer> modelIds) {
        return getRequestLatencyStats(startDate, endDate, userId, teamId, providerId, null, apiKeyId,
            errorsOnly, modelIds, null, List.of());
    }

    public Map<String, Object> getRequestLatencyStats(String startDate, String endDate,
            Integer userId, Integer teamId, Integer providerId, String providerType, Integer apiKeyId,
            boolean errorsOnly, List<Integer> modelIds, String status, List<Integer> providerIds) {
        ZonedDateTime now = ZonedDateTime.now(ZoneOffset.UTC);
        ZonedDateTime endDt = endDate != null ? ZonedDateTime.parse(endDate).withZoneSameInstant(ZoneOffset.UTC) : now;
        ZonedDateTime startDt = startDate != null
                ? ZonedDateTime.parse(startDate).withZoneSameInstant(ZoneOffset.UTC)
                : endDt.minusDays(1);
        if (startDt.isAfter(endDt)) {
            throw new IllegalArgumentException("start_date must be before end_date");
        }
        List<Integer> ids = modelIds == null ? List.of() : modelIds;

        List<Map<String, Object>> rows = new ArrayList<>();
        for (RequestLatencyProjection p : logEntryRepository.findRequestLatency(
                Timestamp.from(startDt.toInstant()), Timestamp.from(endDt.toInstant()),
                userId, teamId, providerId, providerType, apiKeyId, ids.isEmpty(), queryIds(ids), errorsOnly,
                status, providerIds.isEmpty(), queryIds(providerIds))) {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("modelId", p.getModelId());
            m.put("modelName", p.getModelName());
            m.put("providerId", p.getProviderId());
            m.put("providerName", p.getProviderName());
            m.put("local", Boolean.TRUE.equals(p.getLocal()));
            m.put("reasoningEffort", p.getReasoningEffort());
            m.put("requestCount", p.getRequestCount());
            m.put("errorCount", p.getErrorCount());
            m.put("queueP50Ms", p.getQueueP50Ms());
            m.put("queueP95Ms", p.getQueueP95Ms());
            m.put("upstreamP50Ms", p.getUpstreamP50Ms());
            m.put("upstreamP95Ms", p.getUpstreamP95Ms());
            m.put("ttftSamples", p.getTtftSamples());
            m.put("ttftP50Ms", p.getTtftP50Ms());
            m.put("ttftP95Ms", p.getTtftP95Ms());
            Map<String, Object> timeline = new LinkedHashMap<>();
            timeline.put("samples", p.getTimelineSamples());
            timeline.put("logosP50Ms", p.getTimelineLogosP50Ms());
            timeline.put("logosP95Ms", p.getTimelineLogosP95Ms());
            timeline.put("providerFirstP50Ms", p.getTimelineProviderFirstP50Ms());
            timeline.put("providerFirstP95Ms", p.getTimelineProviderFirstP95Ms());
            timeline.put("afterFirstP50Ms", p.getTimelineAfterFirstP50Ms());
            timeline.put("afterFirstP95Ms", p.getTimelineAfterFirstP95Ms());
            m.put("timeline", timeline);
            rows.add(m);
        }

        Map<String, Object> range = new LinkedHashMap<>();
        range.put("start", startDt.toInstant().toString());
        range.put("end", endDt.toInstant().toString());

        Map<String, Object> payload = new LinkedHashMap<>();
        payload.put("range", range);
        payload.put("rows", rows);
        return payload;
    }

    /**
     * What the filter dropdowns should offer for this range.
     *
     * Its own call rather than part of the aggregates: those go out every few
     * seconds to every open session, and these two lists change only when the
     * range or the team does. Requesters are narrowed to {@code teamId} when one
     * is picked — that is the whole point, since the platform's full user list
     * runs long enough to be unusable without a search box, and most of it has
     * never made a request at all. Providers are narrowed the same way by team
     * and requester, never by the selected provider, because this list is that
     * picker.
     */
    public Map<String, Object> getScopeOptions(String startDate, String endDate, Integer teamId) {
        return getScopeOptions(startDate, endDate, teamId, null, null, false);
    }

    public Map<String, Object> getScopeOptions(String startDate, String endDate, Integer teamId,
                                               Integer userId, Integer providerId, boolean errorsOnly) {
        return getScopeOptions(startDate, endDate, teamId, userId, providerId, null, null, errorsOnly, List.of());
    }

    /**
     * Same as above, with the application and service keys the requester
     * picker offers next to the people. Like the requesters they are narrowed
     * by team, provider and provider type; the provider and model lists are
     * narrowed by the selected key in turn. The provider list itself is never
     * narrowed — it is the picker the type and provider selections switch
     * between.
     */
    public Map<String, Object> getScopeOptions(String startDate, String endDate, Integer teamId,
                                               Integer userId, Integer providerId, String providerType,
                                               Integer apiKeyId, boolean errorsOnly,
                                               List<Integer> providerIds) {
        ZonedDateTime now = ZonedDateTime.now(ZoneOffset.UTC);
        ZonedDateTime endDt = endDate != null ? ZonedDateTime.parse(endDate).withZoneSameInstant(ZoneOffset.UTC) : now;
        ZonedDateTime startDt = startDate != null
                ? ZonedDateTime.parse(startDate).withZoneSameInstant(ZoneOffset.UTC)
                : endDt.minusDays(30);
        if (startDt.isAfter(endDt)) {
            throw new IllegalArgumentException("start_date must be before end_date");
        }
        Timestamp startTs = Timestamp.from(startDt.toInstant());
        Timestamp endTs = Timestamp.from(endDt.toInstant());

        Map<String, Object> payload = new LinkedHashMap<>();
        payload.put("teams", toScopeOptions(logEntryRepository.findTeamsWithTraffic(startTs, endTs, providerId, providerType, errorsOnly,
            providerIds.isEmpty(), queryIds(providerIds))));
        payload.put("requesters",
            toScopeOptions(logEntryRepository.findRequestersWithTraffic(startTs, endTs, teamId, providerId, providerType, errorsOnly,
                providerIds.isEmpty(), queryIds(providerIds))));
        payload.put("providers", logEntryRepository.findProvidersWithTraffic(startTs, endTs, teamId, userId, apiKeyId, errorsOnly)
            .stream().map(RequestLogStatsService::toProviderScopeOptions).toList());
        payload.put("apiKeys",
            toScopeOptions(logEntryRepository.findApiKeysWithTraffic(startTs, endTs, teamId, providerId, providerType, errorsOnly,
                providerIds.isEmpty(), queryIds(providerIds))));
        payload.put("models",
            toScopeOptions(logEntryRepository.findModelsWithTraffic(startTs, endTs, teamId, userId, providerId, providerType, apiKeyId, errorsOnly,
                providerIds.isEmpty(), queryIds(providerIds))));
        return payload;
    }

    private static Map<String, Object> toProviderScopeOptions(ProviderOptionProjection p) {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("id", p.getId());
        m.put("label", p.getLabel());
        m.put("requestCount", p.getRequestCount());
        m.put("type", p.getType());
        return m;
    }

    private static List<Map<String, Object>> toScopeOptions(List<ScopeOptionProjection> rows) {
        return rows.stream()
            .map(p -> {
                Map<String, Object> m = new LinkedHashMap<>();
                m.put("id", p.getId());
                m.put("label", p.getLabel());
                m.put("requestCount", p.getRequestCount());
                return m;
            })
            .toList();
    }

    private Map<String, Object> queryTotals(Timestamp start, Timestamp end, Integer userId, Integer teamId,
                                            Integer providerId, String providerType, Integer apiKeyId, boolean errorsOnly,
                                            List<Integer> modelIds, String lifecycleStatus, List<Integer> providerIds) {
        RequestLogTotalsProjection p = logEntryRepository.findTotals(
            start, end, userId, teamId, providerId, providerType, apiKeyId, modelIds.isEmpty(), queryIds(modelIds), errorsOnly, lifecycleStatus, providerIds.isEmpty(), queryIds(providerIds));
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("requests", p.getRequests());
        m.put("cloudRequests", p.getCloudRequests());
        m.put("localRequests", p.getLocalRequests());
        m.put("coldStarts", p.getColdStarts());
        m.put("warmStarts", p.getWarmStarts());
        m.put("avgQueueSeconds", p.getAvgQueueSeconds());
        m.put("avgRunSeconds", p.getAvgRunSeconds());
        m.put("totalTokens", p.getTotalTokens() != null ? p.getTotalTokens() : 0L);
        m.put("cloudCostMicroCents", p.getCloudCostMicroCents() != null ? p.getCloudCostMicroCents() : 0L);
        return m;
    }

    private Map<String, Integer> queryStatusCounts(Timestamp start, Timestamp end, Integer userId, Integer teamId,
                                                   Integer providerId, String providerType, Integer apiKeyId, boolean errorsOnly,
                                                   List<Integer> modelIds, String lifecycleStatus, List<Integer> providerIds) {
        Map<String, Integer> counts = new LinkedHashMap<>();
        for (StatusCountProjection p : logEntryRepository.findStatusCounts(
                start, end, userId, teamId, providerId, providerType, apiKeyId, modelIds.isEmpty(), queryIds(modelIds), errorsOnly, lifecycleStatus, providerIds.isEmpty(), queryIds(providerIds))) {
            String status = p.getStatus() == null ? "pending" : p.getStatus().toLowerCase();
            if ("unknown".equals(status)) status = "pending";
            counts.put(status, p.getCnt());
        }
        return counts;
    }

    private List<Map<String, Object>> queryModelBreakdown(Timestamp start, Timestamp end, Integer userId, Integer teamId,
                                                          Integer providerId, String providerType, Integer apiKeyId, boolean errorsOnly,
                                                          List<Integer> modelIds, String lifecycleStatus, List<Integer> providerIds) {
        return logEntryRepository.findModelBreakdown(
                start, end, userId, teamId, providerId, providerType, apiKeyId, modelIds.isEmpty(), queryIds(modelIds), errorsOnly, lifecycleStatus, providerIds.isEmpty(), queryIds(providerIds)).stream()
            .map(p -> {
                Map<String, Object> m = new LinkedHashMap<>();
                // A named orphan survives model deletion; an unresolved
                // request also has a null ID but is not a deleted model.
                m.put("modelId", p.getModelId());
                m.put("modelName", p.getModelName());
                m.put("modelDeleted", Boolean.TRUE.equals(p.getModelDeleted()));
                m.put("requestCount", p.getRequestCount());
                m.put("avgQueueSeconds", p.getAvgQueueSeconds());
                m.put("avgRunSeconds", p.getAvgRunSeconds());
                m.put("coldStarts", p.getColdStarts());
                m.put("warmStarts", p.getWarmStarts());
                m.put("errorCount", p.getErrorCount());
                return m;
            })
            .toList();
    }

    private List<Map<String, Object>> queryTimeSeries(Timestamp start, Timestamp end, int bucketSeconds,
                                                      boolean useRollup, Integer userId, Integer teamId,
                                                      Integer providerId, String providerType, Integer apiKeyId, boolean errorsOnly,
                                                      List<Integer> modelIds, String lifecycleStatus, List<Integer> providerIds) {
        return logEntryRepository.findTimeSeries(start, end, bucketSeconds, useRollup, userId, teamId, providerId, providerType, apiKeyId,
                modelIds.isEmpty(), queryIds(modelIds), errorsOnly, lifecycleStatus, providerIds.isEmpty(), queryIds(providerIds)).stream()
            .filter(p -> p.getBucketTs() != null)
            .map(p -> {
                Map<String, Object> m = new LinkedHashMap<>();
                m.put("timestamp", (long) (double) p.getBucketTs() * 1000L);
                m.put("label", "");
                m.put("cloud", p.getCloud());
                m.put("local", p.getLocal());
                m.put("total", p.getTotal());
                m.put("avgRunSeconds", p.getAvgRunSeconds());
                return m;
            })
            .toList();
    }

    private List<Map<String, Object>> queryModelTimeSeries(Timestamp start, Timestamp end, int bucketSeconds,
                                                           boolean useRollup, Integer userId, Integer teamId,
                                                           Integer providerId, String providerType, Integer apiKeyId, boolean errorsOnly,
                                                           List<Integer> modelIds, String lifecycleStatus, List<Integer> providerIds) {
        List<Map<String, Object>> result = new ArrayList<>();
        for (ModelTimeSeriesProjection p : logEntryRepository.findModelTimeSeries(start, end, bucketSeconds, useRollup,
                userId, teamId, providerId, providerType, apiKeyId, modelIds.isEmpty(), queryIds(modelIds), errorsOnly, lifecycleStatus, providerIds.isEmpty(), queryIds(providerIds))) {
            if (p.getBucketTs() == null) continue;
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("timestamp", (long) (double) p.getBucketTs() * 1000L);
            m.put("modelId", p.getModelId());
            m.put("modelName", p.getModelName());
            m.put("count", p.getCount());
            result.add(m);
        }
        return result;
    }



    // Hibernate expands IN collections; keep even an unrestricted query syntactically valid.
    private static List<Integer> queryIds(List<Integer> ids) {
        return ids.isEmpty() ? List.of(-1) : ids;
    }

    static int chooseBucketSeconds(long durationSeconds, int targetBuckets) {
        double rawBucket = Math.max((double) durationSeconds / targetBuckets, 60);
        // A ~month-long window is daily even if the client still asks for ~96
        // buckets, which used to land on six-hour bars. Shorter windows keep
        // the target-bucket rounding (five-minute bars on a calendar day,
        // hourly on a week).
        if (durationSeconds >= 14L * 86_400 && durationSeconds <= 45L * 86_400) {
            rawBucket = 86_400;
        }
        int best = NICE_BUCKETS[0];
        double bestDiff = Math.abs(rawBucket - best);
        for (int c : NICE_BUCKETS) {
            double diff = Math.abs(rawBucket - c);
            if (diff < bestDiff) { best = c; bestDiff = diff; }
        }
        return best;
    }
}
