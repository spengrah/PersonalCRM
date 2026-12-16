-- osa_distance(a, b, max_distance) is the optimal string alignment distance
-- between a and b: the fewest single-character insertions, deletions,
-- substitutions and swaps of two adjacent characters that turn a into b, where
-- no substring is edited twice. Contact search's typo match compares words
-- with it, so "jhon" is one edit from "john". When the distance exceeds
-- max_distance, it returns max_distance + 1.
--
-- It fills only the cells within max_distance of the diagonal, since a path
-- through any other cell costs more than max_distance, and it stops at the
-- first row whose every cell exceeds max_distance. Comparisons are
-- case-sensitive; the caller lowercases.
CREATE FUNCTION osa_distance(a text, b text, max_distance int) RETURNS int
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE AS $$
DECLARE
    ca text[] := string_to_array(a, NULL);
    cb text[] := string_to_array(b, NULL);
    m int := length(a);
    n int := length(b);
    beyond int := max_distance + 1;
    before_prev int[];
    prev int[];
    cur int[];
    row_min int;
    cell int;
BEGIN
    IF abs(m - n) > max_distance THEN
        RETURN beyond;
    END IF;
    -- Rows are indexed 0..n; a cell outside the band holds beyond.
    prev := array_fill(beyond, ARRAY[n + 1], ARRAY[0]);
    FOR j IN 0 .. least(n, max_distance) LOOP
        prev[j] := j;
    END LOOP;
    before_prev := prev;
    FOR i IN 1 .. m LOOP
        cur := array_fill(beyond, ARRAY[n + 1], ARRAY[0]);
        IF i <= max_distance THEN
            cur[0] := i;
        END IF;
        row_min := cur[0];
        FOR j IN greatest(1, i - max_distance) .. least(n, i + max_distance) LOOP
            cell := least(prev[j] + 1, cur[j - 1] + 1, prev[j - 1] + CASE WHEN ca[i] = cb[j] THEN 0 ELSE 1 END);
            IF i > 1 AND j > 1 AND ca[i] = cb[j - 1] AND ca[i - 1] = cb[j] THEN
                cell := least(cell, before_prev[j - 2] + 1);
            END IF;
            cur[j] := least(cell, beyond);
            row_min := least(row_min, cur[j]);
        END LOOP;
        IF row_min > max_distance THEN
            RETURN beyond;
        END IF;
        before_prev := prev;
        prev := cur;
    END LOOP;
    RETURN prev[n];
END;
$$;
