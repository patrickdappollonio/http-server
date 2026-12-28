//! Directory entry sorting utilities.

use std::cmp::Ordering;

/// Orders directory entries with directories before files, then case-insensitively by name.
#[must_use]
pub fn cmp_folders_first(a_is_dir: bool, a_name: &str, b_is_dir: bool, b_name: &str) -> Ordering {
    match (a_is_dir, b_is_dir) {
        (true, false) => Ordering::Less,
        (false, true) => Ordering::Greater,
        _ => a_name
            .to_lowercase()
            .cmp(&b_name.to_lowercase())
            .then_with(|| a_name.cmp(b_name)),
    }
}

/// Sorts `entries` in place with directories first and case-insensitive UTF-8 name order.
pub fn sort_folders_first<T, F>(entries: &mut [T], mut key: F)
where
    F: FnMut(&T) -> (bool, &str),
{
    entries.sort_by(|a, b| {
        let (a_dir, a_name) = key(a);
        let (b_dir, b_name) = key(b);
        cmp_folders_first(a_dir, a_name, b_dir, b_name)
    });
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn sorts_folders_before_files_case_insensitively() {
        let mut items = vec![
            (false, "zebra.txt"),
            (true, "Beta"),
            (false, "Alpha.txt"),
            (true, "alpha"),
            (false, "beta.txt"),
            (true, "Gamma"),
        ];

        sort_folders_first(&mut items, |item| (item.0, item.1));

        assert_eq!(
            items,
            vec![
                (true, "alpha"),
                (true, "Beta"),
                (true, "Gamma"),
                (false, "Alpha.txt"),
                (false, "beta.txt"),
                (false, "zebra.txt"),
            ]
        );
    }

    #[test]
    fn cmp_orders_utf8_lowercase_bytes() {
        assert_eq!(cmp_folders_first(true, "z", false, "a"), Ordering::Less);
        assert_eq!(cmp_folders_first(false, "a", true, "z"), Ordering::Greater);
        assert_eq!(cmp_folders_first(false, "Ä", false, "b"), Ordering::Greater);
    }

    #[test]
    fn cmp_breaks_case_insensitive_ties_by_raw_name() {
        assert_eq!(
            cmp_folders_first(false, "Alpha.txt", false, "alpha.txt"),
            Ordering::Less
        );
        assert_eq!(
            cmp_folders_first(false, "alpha.txt", false, "Alpha.txt"),
            Ordering::Greater
        );
        assert_eq!(cmp_folders_first(true, "Dir", true, "dir"), Ordering::Less);

        let mut items = vec![
            (false, "alpha.txt"),
            (false, "Alpha.txt"),
            (false, "ALPHA.txt"),
        ];
        sort_folders_first(&mut items, |item| (item.0, item.1));
        assert_eq!(
            items,
            vec![
                (false, "ALPHA.txt"),
                (false, "Alpha.txt"),
                (false, "alpha.txt"),
            ]
        );
    }
}
