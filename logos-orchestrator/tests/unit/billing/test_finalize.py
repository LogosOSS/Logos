from logos.billing.finalize import finalize_billing_inputs, image_tool_billing


def test_finalize_merges_usage_quantities_and_tier():
    req = {"messages": [{"role": "user", "content": "hello there"}]}
    resp = {
        "service_tier": "flex",
        "usage": {"prompt_tokens": 5, "completion_tokens": 2},
        "choices": [{"message": {"content": "hi"}}],
    }
    usage, tier = finalize_billing_inputs(req, resp, "v1/chat/completions")
    assert tier == "flex"
    assert usage["prompt_tokens"] == 5
    assert usage["completion_tokens"] == 2
    assert usage["billed_requests"] == 1
    assert usage["billed_input_characters"] == len("hello there")
    assert usage["billed_output_characters"] == len("hi")


def test_finalize_no_usage_object_still_returns_request_quantity():
    usage, tier = finalize_billing_inputs({}, {"choices": []}, "v1/chat/completions")
    assert usage == {"billed_requests": 1}
    assert tier is None


def test_finalize_binary_output_keeps_request_derived_media_duration():
    usage, tier = finalize_billing_inputs(
        {"duration": 1.25},
        b"binary media",
        "v1/audio/speech",
    )
    assert usage == {"billed_requests": 1, "billed_output_milliseconds": 1250}
    assert tier is None


def test_finalize_rejects_raw_billed_namespace_key():
    resp = {"usage": {"prompt_tokens": 5, "completion_tokens": 2, "billed_requests": 99}}
    usage, _ = finalize_billing_inputs({}, resp, "v1/chat/completions")
    # A provider-supplied billed_* key is dropped; the locally derived count wins.
    assert usage["billed_requests"] == 1
    assert usage["prompt_tokens"] == 5
    assert usage["completion_tokens"] == 2


def test_finalize_verbose_audio_duration_matches_stored_billing_input():
    usage, tier = finalize_billing_inputs(
        {"file": "audio"},
        {"text": "transcribed", "duration": "3.3596875"},
        "v1/audio/transcriptions",
    )
    assert usage == {"audio_milliseconds": 3360, "billed_requests": 1}
    assert tier is None


def test_image_tool_bills_the_reported_modalities_separately_from_the_chat_model():
    request = {"tools": [{"type": "image_generation", "model": "image-alias"}]}
    response = {
        "usage": {"input_tokens": 15, "output_tokens": 9},
        "tool_usage": {
            "image_gen": {
                "input_tokens": 57,
                "input_tokens_details": {"image_tokens": 0, "text_tokens": 57},
                "output_tokens": 458,
                "output_tokens_details": {"image_tokens": 272, "text_tokens": 186},
                "total_tokens": 515,
                "unexpected_private_field": "irrelevant",
            }
        },
        "output": [{"type": "image_generation_call", "result": "encoded-image"}],
    }
    assert image_tool_billing(request, response) == (
        "image-alias",
        {
            "prompt_tokens": 57,
            "prompt_text_tokens": 57,
            "prompt_image_tokens": 0,
            "completion_tokens": 458,
            "completion_text_tokens": 186,
            "completion_image_tokens": 272,
            "total_tokens": 515,
            "billed_output_images": 1,
        },
    )
    main, _ = finalize_billing_inputs(request, response, "/v1/responses")
    assert main == {"prompt_tokens": 15, "completion_tokens": 9, "billed_requests": 1}


def test_image_tool_invocation_with_missing_usage_and_unused_tool_have_distinct_prices():
    request = {"tools": [{"type": "image_generation"}]}
    assert image_tool_billing(request, {"output": [{"type": "message"}]}) is None
    assert image_tool_billing(request, {"tool_usage": {"image_gen": {}}, "output": []}) is None
    assert image_tool_billing(request, {"tool_usage": {"image_gen": {"output_tokens": 0}}}) is None
    output = {"output": [{"type": "image_generation_call"}]}
    assert image_tool_billing(request, output) == ("gpt-image-1", {})
    assert image_tool_billing({}, output) == (None, {})


def test_only_returned_images_with_known_sizes_contribute_to_total_pixels():
    first = {"type": "image_generation_call", "size": "1024x1024", "result": "encoded"}
    last = {"type": "image_generation_call", "size": "1536x1024", "result": "encoded"}
    _, quantities = image_tool_billing({}, {"output": [first, last, {"type": "image_generation_call"}]})
    assert quantities == {"billed_output_images": 2, "billed_output_pixels": 1024 * (1024 + 1536)}
    _, unknown = image_tool_billing({}, {"output": [first, dict(last, size="auto")]})
    assert unknown == {"billed_output_images": 2}


def test_image_cache_details_are_numeric_disjoint_subsets_and_missing_output_details_stay_unknown_for_tool():
    response = {
        "tool_usage": {
            "image_gen": {
                "output_tokens": 458,
                "input_tokens_details": {
                    "cached_tokens": 7,
                    "cached_tokens_details": {"cached_text_tokens": 5, "cached_image_tokens": 2},
                    "text_tokens": True,
                    "image_tokens": -8,
                },
            }
        }
    }
    assert image_tool_billing({}, response) == (
        None,
        {
            "completion_tokens": 458,
            "prompt_cached_tokens": 7,
            "prompt_cache_read_text_tokens": 5,
            "prompt_cache_read_image_tokens": 2,
        },
    )


def test_direct_image_api_uses_image_output_counts_only_when_breakdown_is_absent():
    request = {"model": "gpt-image-1.5"}
    reported = {"input_tokens": 5, "output_tokens": 272, "input_tokens_details": {"text_tokens": 5, "image_tokens": 0}}
    response = {"data": [{"b64_json": "image"}], "usage": reported}
    direct, _ = finalize_billing_inputs(request, response, "/v1/images/generations")
    assert direct["image_generation_request"] == direct["billed_output_images"] == 1
    assert direct["prompt_text_tokens"] == 5
    assert direct["completion_image_tokens"] == 272

    reported["output_tokens_details"] = {"text_tokens": 32, "image_tokens": 240}
    detailed, _ = finalize_billing_inputs(request, response, "/v1/images/generations")
    assert detailed["completion_image_tokens"] == 240
    assert detailed["completion_text_tokens"] == 32
