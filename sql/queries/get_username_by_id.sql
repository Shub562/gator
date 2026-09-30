-- name: GetUserNameByID :one
SELECT name FROM users WHERE id = $1;
